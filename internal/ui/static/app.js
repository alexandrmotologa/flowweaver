(() => {
  "use strict";

  const state = {
    summary: null,
    dlqItems: [],
    selectedDLQId: null,
    approvals: [],
    events: [],
    sseState: "connecting",
  };

  const $ = (id) => document.getElementById(id);

  function fmtUSD(microUSD) {
    return "$" + (Number(microUSD || 0) / 1_000_000).toFixed(4);
  }

  function fmtTime(unixSec) {
    if (!unixSec) return "-";
    const d = new Date(unixSec * 1000);
    return d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }

  function escapeHTML(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function prettyJSON(raw) {
    if (!raw) return "{}";
    try {
      return JSON.stringify(JSON.parse(raw), null, 2);
    } catch {
      return raw;
    }
  }

  function notify(msg, type = "ok") {
    const region = $("toast-region");
    const el = document.createElement("div");
    el.className = `toast ${type}`;
    el.textContent = msg;
    region.appendChild(el);
    setTimeout(() => {
      el.remove();
    }, 3600);
  }

  async function api(url, options = {}) {
    const res = await fetch(url, {
      headers: { "Content-Type": "application/json", ...(options.headers || {}) },
      ...options,
    });
    const text = await res.text();
    let data = {};
    try {
      data = text ? JSON.parse(text) : {};
    } catch {
      data = { raw: text };
    }
    if (!res.ok) {
      throw new Error(data.message || data.error || `HTTP ${res.status}`);
    }
    return data;
  }

  function setSSEState(nextState, label) {
    state.sseState = nextState;
    const pill = $("sse-status");
    pill.dataset.state = nextState;
    $("sse-label").textContent = label;
  }

  function pillClass(value) {
    return "status-pill pill-" + String(value || "neutral").toLowerCase();
  }

  function renderSummary() {
    const data = state.summary;
    if (!data || !data.summary) return;
    const s = data.summary;

    $("sum-saved-usd").textContent = fmtUSD(s.dedup_saved_micro_usd);
    $("sum-suppressed-count").textContent = `${s.dedup_suppressed_total} duplicate${s.dedup_suppressed_total === 1 ? "" : "s"} suppressed`;
    $("sum-spend").textContent = `${fmtUSD(s.hourly_spend_micro_usd)} / ${fmtUSD(s.daily_spend_micro_usd)}`;
    $("sum-breakers").textContent = String(s.open_breakers);
    $("sum-dlq").textContent = String(s.pending_dlq_total + s.held_budget_total);
    $("sum-approvals").textContent = String(s.pending_approvals_total);

    $("badge-dlq").textContent = String(s.pending_dlq_total + s.held_budget_total);
    $("badge-approvals").textContent = String(s.pending_approvals_total);

    if (data.sim_mode) {
      $("sim-mode-select").value = data.sim_mode;
    }

    syncWorkflowSelects(s.workflows || []);
    renderWorkflowCards(s.workflows || []);
  }

  function syncWorkflowSelects(workflows) {
    const dlqSel = $("dlq-wf-filter");
    const customSel = $("custom-wf-select");
    const prevDlq = dlqSel.value || "ALL";
    const prevCustom = customSel.value || "";

    dlqSel.innerHTML = `<option value="ALL">All Workflows</option>` +
      workflows.map((w) => `<option value="${escapeHTML(w.slug)}">${escapeHTML(w.slug)}</option>`).join("");
    dlqSel.value = workflows.some((w) => w.slug === prevDlq) ? prevDlq : "ALL";

    customSel.innerHTML = workflows.map((w) => `<option value="${escapeHTML(w.slug)}">${escapeHTML(w.slug)}</option>`).join("");
    if (workflows.some((w) => w.slug === prevCustom)) {
      customSel.value = prevCustom;
    }
  }

  function renderWorkflowCards(workflows) {
    const grid = $("workflow-grid");
    if (!workflows.length) {
      grid.innerHTML = `<div class="empty-state"><p class="empty-title">No workflows registered</p></div>`;
      return;
    }
    grid.innerHTML = workflows.map((wf) => {
      const pct = wf.hourly_cap_micro_usd > 0
        ? Math.min(100, Math.round((wf.hourly_spend_micro_usd / wf.hourly_cap_micro_usd) * 100))
        : 0;
      const fillClass = pct >= 100 || wf.breaker_state === "OPEN" ? "over" : pct >= 75 ? "warn" : "";
      const isOpen = wf.breaker_state === "OPEN";
      return `
        <article class="wf-card">
          <div class="wf-card-top">
            <div>
              <h2 class="wf-name">${escapeHTML(wf.name)}</h2>
              <div class="wf-slug mono">${escapeHTML(wf.slug)}</div>
            </div>
            <span class="${pillClass(wf.breaker_state)}">${escapeHTML(wf.breaker_state)}</span>
          </div>
          <div class="spend-meter">
            <div class="spend-labels mono">
              <span>1h Spend: ${fmtUSD(wf.hourly_spend_micro_usd)} / ${fmtUSD(wf.hourly_cap_micro_usd)}</span>
              <span>${pct}%</span>
            </div>
            <div class="meter-track"><div class="meter-fill ${fillClass}" style="width:${pct}%"></div></div>
          </div>
          <div class="wf-stats-row mono">
            <span>Dedup: ${wf.dedup_suppressed_count}</span>
            <span>DLQ: ${wf.pending_dlq_count}</span>
            <span>Held: ${wf.held_budget_count}</span>
            <span>Approvals: ${wf.pending_approvals_count}</span>
          </div>
          <div class="wf-actions">
            ${isOpen
              ? `<button type="button" class="btn btn-secondary btn-sm breaker-action" data-slug="${escapeHTML(wf.slug)}" data-state="CLOSED">Reset Breaker<span class="sr-only"> for ${escapeHTML(wf.name)}</span></button>
                 <button type="button" class="btn btn-amber btn-sm breaker-action" data-slug="${escapeHTML(wf.slug)}" data-state="HALF_OPEN">Probe Half-Open<span class="sr-only"> for ${escapeHTML(wf.name)}</span></button>`
              : `<button type="button" class="btn btn-danger btn-sm breaker-action" data-slug="${escapeHTML(wf.slug)}" data-state="OPEN">Trip Breaker<span class="sr-only"> for ${escapeHTML(wf.name)}</span></button>`}
            <button type="button" class="btn btn-ghost btn-sm quick-test-btn" data-slug="${escapeHTML(wf.slug)}">Send Test<span class="sr-only"> to ${escapeHTML(wf.name)}</span></button>
          </div>
        </article>
      `;
    }).join("");
  }

  function renderDLQList() {
    const list = $("dlq-list");
    if (!state.dlqItems.length) {
      list.innerHTML = `<div class="empty-state"><p class="empty-title">No matching DLQ records</p><p class="empty-copy">Capture a 503 failure, invalid currency, or open-breaker hold from the Chaos Tester.</p></div>`;
      $("dlq-detail").classList.add("hidden");
      $("dlq-empty-inspector").classList.remove("hidden");
      return;
    }

    if (!state.selectedDLQId || !state.dlqItems.some((i) => i.id === state.selectedDLQId)) {
      state.selectedDLQId = state.dlqItems[0].id;
    }

    list.innerHTML = state.dlqItems.map((item) => {
      const selected = item.id === state.selectedDLQId ? "selected" : "";
      return `
        <button type="button" class="dlq-item ${selected}" data-dlq-id="${escapeHTML(item.id)}">
          <div class="dlq-item-top">
            <span class="dlq-item-id mono">${escapeHTML(item.id)}</span>
            <span class="${pillClass(item.status)}">${escapeHTML(item.status)}</span>
          </div>
          <div class="dlq-item-sub mono">
            <span>${escapeHTML(item.workflow_slug)}</span>
            <span>HTTP ${item.last_http_status || 0} / Try ${item.attempt_count}</span>
          </div>
          <div class="dlq-item-sub mono">
            <span>${escapeHTML(item.event_id)}</span>
            <span>${fmtTime(item.updated_at)}</span>
          </div>
        </button>
      `;
    }).join("");

    renderDLQInspector();
  }

  function renderDLQInspector() {
    const item = state.dlqItems.find((i) => i.id === state.selectedDLQId);
    if (!item) {
      $("dlq-detail").classList.add("hidden");
      $("dlq-empty-inspector").classList.remove("hidden");
      return;
    }

    $("dlq-empty-inspector").classList.add("hidden");
    $("dlq-detail").classList.remove("hidden");

    $("ins-id").textContent = item.id;
    $("ins-meta").textContent = `${item.workflow_slug} | event: ${item.event_id} | attempts: ${item.attempt_count}`;
    const pill = $("ins-status-pill");
    pill.className = pillClass(item.status);
    pill.textContent = item.status;

    $("ins-error-box").textContent = item.last_error || item.failure_reason || "Captured for operator inspection";
    $("ins-headers").textContent = prettyJSON(item.headers_json);
    $("ins-original").textContent = prettyJSON(item.original_payload);
    const editor = $("ins-patched-input");
    if (document.activeElement !== editor || editor.dataset.dlqId !== item.id) {
      editor.value = prettyJSON(item.patched_payload || item.original_payload);
      editor.dataset.dlqId = item.id;
    }
    validatePatchEditor();

    const isResolved = item.status === "RESOLVED";
    $("save-patch-btn").disabled = isResolved;
    $("replay-one-btn").disabled = isResolved;
    $("force-replay-btn").disabled = isResolved;

    let history = [];
    try {
      history = JSON.parse(item.patch_history_json || "[]");
    } catch {
      history = [];
    }
    const histEl = $("ins-history");
    if (!history.length) {
      histEl.innerHTML = `<div class="history-entry">No manual payload patches recorded yet.</div>`;
    } else {
      histEl.innerHTML = history.slice().reverse().map((h) => `
        <div class="history-entry mono">
          <strong>${fmtTime(h.timestamp)}</strong> by ${escapeHTML(h.actor)}${h.note ? " — " + escapeHTML(h.note) : ""}
        </div>
      `).join("");
    }
  }

  function validatePatchEditor() {
    const val = $("ins-patched-input").value;
    const badge = $("json-valid-indicator");
    try {
      JSON.parse(val);
      badge.className = "json-badge valid";
      badge.textContent = "Valid JSON";
      return true;
    } catch {
      badge.className = "json-badge invalid";
      badge.textContent = "Invalid JSON";
      return false;
    }
  }

  function renderApprovals() {
    const el = $("approvals-list");
    if (!state.approvals.length) {
      el.innerHTML = `<div class="empty-state"><p class="empty-title">No approval holds in queue</p><p class="empty-copy">High-risk workflows and threshold-exceeding payloads pause here for single-use HMAC-SHA256 sign-off.</p></div>`;
      return;
    }
    el.innerHTML = state.approvals.map((a) => {
      const pending = a.status === "AWAITING_APPROVAL";
      const sigPreview = a.approve_token ? a.approve_token.slice(0, 28) + "..." : "nonce-consumed";
      return `
        <article class="approval-card">
          <div class="wf-card-top">
            <div>
              <strong class="mono">${escapeHTML(a.id)}</strong>
              <div class="wf-slug mono">${escapeHTML(a.workflow_slug)} | ${escapeHTML(a.event_id)}</div>
            </div>
            <span class="${pillClass(a.status)}">${escapeHTML(a.status)}</span>
          </div>
          <div class="wf-stats-row mono">
            <span>Reason: ${escapeHTML(a.reason)}</span>
            <span>Expires: ${fmtTime(a.expires_at)}</span>
          </div>
          <div class="wf-stats-row mono">
            <span>HMAC Token: ${escapeHTML(sigPreview)}</span>
          </div>
          <pre class="code-pre mono">${escapeHTML(prettyJSON(a.payload_json))}</pre>
          ${pending ? `
            <div class="approval-actions">
              <button type="button" class="btn btn-primary btn-sm approve-decide-btn" data-id="${escapeHTML(a.id)}" data-token="${escapeHTML(a.approve_token)}" data-action="approve">Sign &amp; Approve<span class="sr-only"> ${escapeHTML(a.id)}</span></button>
              <button type="button" class="btn btn-danger btn-sm approve-decide-btn" data-id="${escapeHTML(a.id)}" data-token="${escapeHTML(a.reject_token)}" data-action="reject">Reject<span class="sr-only"> ${escapeHTML(a.id)}</span></button>
            </div>
          ` : `
            <div class="wf-stats-row mono">
              <span>Decided by ${escapeHTML(a.decided_by || "operator")} at ${fmtTime(a.decided_at)}</span>
            </div>
          `}
        </article>
      `;
    }).join("");
  }

  function renderEvents() {
    $("badge-events").textContent = String(state.events.length);
    const tbody = $("events-tbody");
    if (!state.events.length) {
      tbody.innerHTML = `<tr><td colspan="8" class="empty-state">No webhook telemetry recorded yet.</td></tr>`;
      return;
    }
    tbody.innerHTML = state.events.map((ev) => `
      <tr>
        <td class="mono">${fmtTime(ev.created_at)}</td>
        <td class="mono">${escapeHTML(ev.workflow_slug)}</td>
        <td class="mono">${escapeHTML(ev.event_id)}</td>
        <td><span class="${pillClass(ev.outcome)}">${escapeHTML(ev.outcome)}</span></td>
        <td class="mono">${ev.http_status || "-"}</td>
        <td class="mono">${ev.latency_ms}ms</td>
        <td class="mono">${fmtUSD(ev.cost_micro_usd)}</td>
        <td>${escapeHTML(ev.detail)}</td>
      </tr>
    `).join("");
  }

  async function refreshAll() {
    try {
      const dlqStatus = $("dlq-status-filter").value;
      const dlqWf = $("dlq-wf-filter").value;
      const aprStatus = $("apr-status-filter").value;

      const [sumData, dlqData, aprData, evData] = await Promise.all([
        api("/api/summary"),
        api(`/api/dlq?status=${encodeURIComponent(dlqStatus)}&workflow=${encodeURIComponent(dlqWf)}`),
        api(`/api/approvals?status=${encodeURIComponent(aprStatus)}`),
        api("/api/events?limit=60"),
      ]);

      state.summary = sumData;
      state.dlqItems = dlqData.items || [];
      state.approvals = aprData.items || [];
      state.events = evData.events || [];

      renderSummary();
      renderDLQList();
      renderApprovals();
      renderEvents();
    } catch (err) {
      notify("Failed to refresh telemetry: " + err.message, "err");
    }
  }

  function connectSSE() {
    const es = new EventSource("/api/events/stream");
    es.addEventListener("ready", () => {
      setSSEState("connected", "Live Stream");
    });
    es.addEventListener("telemetry", (e) => {
      try {
        const evt = JSON.parse(e.data);
        state.events = [evt, ...state.events].slice(0, 60);
        renderEvents();
        refreshAll();
      } catch {
        // Ignore malformed frame
      }
    });
    es.onerror = () => {
      setSSEState("disconnected", "Reconnecting");
    };
  }

  function switchTab(tabId) {
    const tabs = [
      { btn: "tab-dlq", panel: "panel-dlq" },
      { btn: "tab-approvals", panel: "panel-approvals" },
      { btn: "tab-stream", panel: "panel-stream" },
    ];
    for (const t of tabs) {
      const active = t.btn === tabId;
      const btn = $(t.btn);
      const panel = $(t.panel);
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
      btn.tabIndex = active ? 0 : -1;
      panel.classList.toggle("active", active);
      panel.classList.toggle("hidden", !active);
    }
  }

  function bindEvents() {
    document.querySelectorAll('[role="tab"]').forEach((btn, idx, all) => {
      btn.addEventListener("click", () => switchTab(btn.id));
      btn.addEventListener("keydown", (e) => {
        if (e.key === "ArrowRight" || e.key === "ArrowLeft") {
          const next = e.key === "ArrowRight" ? (idx + 1) % all.length : (idx - 1 + all.length) % all.length;
          all[next].focus();
          switchTab(all[next].id);
        }
      });
    });

    $("refresh-all-btn").addEventListener("click", refreshAll);

    $("toggle-register-btn").addEventListener("click", () => {
      const panel = $("register-panel");
      const open = panel.classList.toggle("hidden");
      $("toggle-register-btn").setAttribute("aria-expanded", String(!open));
    });
    $("close-register-btn").addEventListener("click", () => {
      $("register-panel").classList.add("hidden");
      $("toggle-register-btn").setAttribute("aria-expanded", "false");
    });

    $("register-workflow-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const form = e.target;
      const payload = {
        slug: form.slug.value.trim(),
        name: form.name.value.trim(),
        target_url: form.target_url.value.trim(),
        hourly_cap_usd: parseFloat(form.hourly_cap_usd.value),
        daily_cap_usd: parseFloat(form.daily_cap_usd.value),
        estimated_cost_usd: parseFloat(form.estimated_cost_usd.value),
        approval_threshold_usd: parseFloat(form.approval_threshold_usd.value || "0"),
        require_human_approval: form.require_human_approval.checked,
      };
      try {
        await api("/api/workflows", { method: "POST", body: JSON.stringify(payload) });
        notify(`Saved workflow ${payload.slug}`);
        $("register-panel").classList.add("hidden");
        $("toggle-register-btn").setAttribute("aria-expanded", "false");
        form.reset();
        await refreshAll();
      } catch (err) {
        notify(err.message, "err");
      }
    });

    $("sim-mode-select").addEventListener("change", async (e) => {
      try {
        await api("/api/sim/mode", { method: "POST", body: JSON.stringify({ mode: e.target.value }) });
        notify(`Simulator mode set to ${e.target.value}`);
      } catch (err) {
        notify(err.message, "err");
      }
    });

    $("workflow-grid").addEventListener("click", async (e) => {
      const brBtn = e.target.closest(".breaker-action");
      if (brBtn) {
        const slug = brBtn.dataset.slug;
        const nextState = brBtn.dataset.state;
        try {
          await api(`/api/workflows/${encodeURIComponent(slug)}/breaker`, {
            method: "POST",
            body: JSON.stringify({ state: nextState }),
          });
          notify(`${slug} breaker set to ${nextState}`);
          await refreshAll();
        } catch (err) {
          notify(err.message, "err");
        }
        return;
      }

      const testBtn = e.target.closest(".quick-test-btn");
      if (testBtn) {
        const slug = testBtn.dataset.slug;
        try {
          const out = await api("/api/sim/trigger", {
            method: "POST",
            body: JSON.stringify({ scenario: "unique", workflow_slug: slug }),
          });
          $("sim-result-output").textContent = JSON.stringify(out, null, 2);
          notify(`Triggered test event for ${slug}`);
          await refreshAll();
        } catch (err) {
          notify(err.message, "err");
        }
      }
    });

    $("dlq-status-filter").addEventListener("change", refreshAll);
    $("dlq-wf-filter").addEventListener("change", refreshAll);
    $("apr-status-filter").addEventListener("change", refreshAll);

    $("dlq-list").addEventListener("click", (e) => {
      const btn = e.target.closest(".dlq-item");
      if (!btn) return;
      state.selectedDLQId = btn.dataset.dlqId;
      renderDLQList();
    });

    $("ins-patched-input").addEventListener("input", validatePatchEditor);

    $("save-patch-btn").addEventListener("click", async () => {
      if (!validatePatchEditor()) {
        notify("Fix JSON syntax errors before saving", "err");
        return;
      }
      try {
        await api(`/api/dlq/${encodeURIComponent(state.selectedDLQId)}/patch`, {
          method: "POST",
          body: JSON.stringify({
            patched_payload: $("ins-patched-input").value,
            note: $("ins-patch-note").value.trim(),
          }),
        });
        $("ins-patch-note").value = "";
        notify("Saved patched JSON snapshot");
        await refreshAll();
      } catch (err) {
        notify(err.message, "err");
      }
    });

    async function replaySelected(bypassBreaker) {
      if (!validatePatchEditor()) {
        notify("Fix JSON syntax errors before replaying", "err");
        return;
      }
      try {
        const data = await api(`/api/dlq/${encodeURIComponent(state.selectedDLQId)}/replay`, {
          method: "POST",
          body: JSON.stringify({
            patched_payload: $("ins-patched-input").value,
            note: $("ins-patch-note").value.trim(),
            bypass_breaker: bypassBreaker,
          }),
        });
        const r = data.result;
        if (r.status === "RESOLVED") {
          notify(`Replayed ${r.dlq_id} to HTTP ${r.http_status}`);
        } else {
          notify(`Replay ${r.status}: ${r.error || "failed"}`, "err");
        }
        await refreshAll();
      } catch (err) {
        notify(err.message, "err");
      }
    }

    $("replay-one-btn").addEventListener("click", () => replaySelected(false));
    $("force-replay-btn").addEventListener("click", () => replaySelected(true));

    $("batch-replay-btn").addEventListener("click", async () => {
      try {
        const data = await api("/api/dlq/replay-batch", {
          method: "POST",
          body: JSON.stringify({ status: "PENDING" }),
        });
        const b = data.batch;
        notify(`Batch replay: ${b.succeeded}/${b.total} resolved (${b.failed} failed, ${b.blocked} blocked)`);
        await refreshAll();
      } catch (err) {
        notify(err.message, "err");
      }
    });

    $("approvals-list").addEventListener("click", async (e) => {
      const btn = e.target.closest(".approve-decide-btn");
      if (!btn) return;
      btn.disabled = true;
      try {
        const res = await api(`/api/approvals/${encodeURIComponent(btn.dataset.id)}/decide`, {
          method: "POST",
          body: JSON.stringify({ token: btn.dataset.token, decided_by: "console-operator" }),
        });
        notify(`Approval ${res.action}d cleanly`);
        await refreshAll();
      } catch (err) {
        notify(err.message, "err");
        btn.disabled = false;
      }
    });

    document.querySelectorAll(".sim-btn").forEach((btn) => {
      btn.addEventListener("click", async () => {
        const scenario = btn.dataset.scenario;
        btn.disabled = true;
        try {
          const out = await api("/api/sim/trigger", {
            method: "POST",
            body: JSON.stringify({ scenario }),
          });
          $("sim-result-output").textContent = JSON.stringify(out, null, 2);
          notify(`Executed scenario: ${scenario}`);
          await refreshAll();
        } catch (err) {
          notify(err.message, "err");
        } finally {
          btn.disabled = false;
        }
      });
    });

    $("custom-webhook-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      try {
        const out = await api("/api/sim/trigger", {
          method: "POST",
          body: JSON.stringify({
            scenario: "custom",
            workflow_slug: $("custom-wf-select").value,
            idem_key: $("custom-idem-key").value.trim(),
            payload: $("custom-payload").value,
          }),
        });
        $("sim-result-output").textContent = JSON.stringify(out, null, 2);
        notify("Dispatched custom webhook");
        await refreshAll();
      } catch (err) {
        notify(err.message, "err");
      }
    });
  }

  document.addEventListener("DOMContentLoaded", () => {
    bindEvents();
    refreshAll();
    connectSSE();
  });
})();
