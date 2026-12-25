(() => {
  "use strict";

  const params = new URLSearchParams(window.location.search);
  if (params.get("surface") === "popover") {
    document.body.classList.add("popover");
  }

  let state = null;
  let showSystem = localStorage.getItem("pa_show_system") === "1";
  let servicesExpanded = false;
  let idleExpanded = false;
  let otherExpanded = false;
  let systemExpanded = false;
  let eventsExpanded = true;
  let eventFilter = "ALL";
  let expandedEvents = new Set();
  let pendingKill = null;
  let toastTimer = null;
  let eventSource = null;

  const $ = (id) => document.getElementById(id);

  const SVG_NS = "http://www.w3.org/2000/svg";
  const ICON_PATHS = {
    lock: ["M7 11V7a5 5 0 0 1 10 0v4", "M5 11h14v9H5z"],
    unlock: ["M7 11V7a5 5 0 0 1 9.9-1", "M5 11h14v9H5z"],
    external: ["M14 4h6v6", "M20 4 10 14", "M19 13v6a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V6a1 1 0 0 1 1-1h6"],
    copy: ["M9 9h10v10H9z", "M5 15H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h10a1 1 0 0 1 1 1v1"],
    stop: ["M6 6h12v12H6z"],
    settings: ["M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6z", "M19.4 15a1.7 1.7 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.7 1.7 0 0 0-1.82-.33 1.7 1.7 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09a1.7 1.7 0 0 0-1-1.51 1.7 1.7 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.7 1.7 0 0 0 .33-1.82 1.7 1.7 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09a1.7 1.7 0 0 0 1.51-1 1.7 1.7 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.7 1.7 0 0 0 1.82.33h.01a1.7 1.7 0 0 0 .99-1.51V3a2 2 0 1 1 4 0v.09a1.7 1.7 0 0 0 1 1.51 1.7 1.7 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.7 1.7 0 0 0-.33 1.82v.01a1.7 1.7 0 0 0 1.51.99H21a2 2 0 1 1 0 4h-.09a1.7 1.7 0 0 0-1.51 1z"],
    refresh: ["M21 12a9 9 0 1 1-2.64-6.36", "M21 3v6h-6"],
    close: ["M18 6 6 18", "M6 6l12 12"],
    alert: ["M12 9v4", "M12 17h.01", "M10.29 3.86 1.82 18a2 2 0 0 0 1.71 3h16.94a2 2 0 0 0 1.71-3L13.71 3.86a2 2 0 0 0-3.42 0z"],
    chevronRight: ["M9 18l6-6-6-6"],
    chevronDown: ["M6 9l6 6 6-6"],
  };

  function icon(name) {
    const svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "1.75");
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("class", "icon");
    svg.setAttribute("aria-hidden", "true");
    for (const d of ICON_PATHS[name] || []) {
      const p = document.createElementNS(SVG_NS, "path");
      p.setAttribute("d", d);
      svg.appendChild(p);
    }
    return svg;
  }

  function el(tag, attrs = {}, children = []) {
    const node = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === "class") node.className = v;
      else if (k === "text") node.textContent = String(v);
      else if (k.startsWith("on") && typeof v === "function") {
        node.addEventListener(k.slice(2).toLowerCase(), v);
      } else {
        node.setAttribute(k, v === true ? "" : String(v));
      }
    }
    for (const ch of Array.isArray(children) ? children : [children]) {
      if (ch === null || ch === undefined || ch === false) continue;
      node.appendChild(typeof ch === "string" ? document.createTextNode(ch) : ch);
    }
    return node;
  }

  function setChevron(id, expanded) {
    const target = $(id);
    if (!target) return;
    target.replaceChildren(icon(expanded ? "chevronDown" : "chevronRight"));
  }

  function hydrateStaticIcons() {
    $("btn-open-browser").replaceChildren(icon("external"));
    $("btn-settings").replaceChildren(icon("settings"));
    $("btn-refresh").replaceChildren(icon("refresh"));
    $("guard-off-icon").replaceChildren(icon("alert"));
    document.querySelectorAll("[data-close].btn-icon").forEach((btn) => {
      btn.replaceChildren(icon("close"));
    });
    setChevron("arrow-services", servicesExpanded);
    setChevron("arrow-idle", idleExpanded);
    setChevron("arrow-other", otherExpanded);
    setChevron("arrow-system", systemExpanded);
    setChevron("arrow-events", eventsExpanded);
  }

  function showToast(msg) {
    const t = $("toast");
    t.textContent = msg;
    t.classList.remove("hidden");
    if (toastTimer) clearTimeout(toastTimer);
    toastTimer = setTimeout(() => t.classList.add("hidden"), 2400);
  }

  async function copyText(text, label = "Copied") {
    try {
      await navigator.clipboard.writeText(text);
      showToast(label);
    } catch {
      const ta = document.createElement("textarea");
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      document.execCommand("copy");
      ta.remove();
      showToast(label);
    }
  }

  async function apiJSON(path, opts = {}) {
    const res = await fetch(path, {
      credentials: "same-origin",
      headers: { "Content-Type": "application/json", ...(opts.headers || {}) },
      ...opts,
    });
    const text = await res.text();
    let data = null;
    if (text) {
      try { data = JSON.parse(text); } catch { data = null; }
    }
    if (!res.ok) {
      const msg = (data && data.error) || text || `HTTP ${res.status}`;
      throw new Error(msg);
    }
    return data;
  }

  function relativeTime(iso) {
    if (!iso) return "";
    const diff = Math.max(0, Math.floor((Date.now() - Date.parse(iso)) / 1000));
    if (diff < 60) return "just now";
    if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
    if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
    return `${Math.floor(diff / 86400)}d ago`;
  }

  function formatTimeShort(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    return d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }

  async function loadState(refresh = false) {
    const q = new URLSearchParams();
    if (showSystem) q.set("show_system", "1");
    if (refresh) q.set("refresh", "1");
    try {
      state = await apiJSON(`/api/state?${q.toString()}`);
      render();
    } catch (err) {
      $("daemon-dot").className = "status-dot offline";
      $("status-summary").textContent = "Daemon offline";
      console.error(err);
    }
  }

  function connectSSE() {
    if (eventSource) eventSource.close();
    eventSource = new EventSource("/api/events", { withCredentials: true });
    let refreshDebounce = null;
    const scheduleLoad = () => {
      if (refreshDebounce) return;
      refreshDebounce = setTimeout(() => {
        refreshDebounce = null;
        loadState(false);
      }, 150);
    };
    eventSource.addEventListener("state_updated", scheduleLoad);
    eventSource.addEventListener("handshake_event", scheduleLoad);
    eventSource.addEventListener("drift_alert", scheduleLoad);
    eventSource.onerror = () => {
      $("daemon-dot").className = "status-dot offline";
      $("status-summary").textContent = "Reconnecting…";
    };
  }

  function countLeases(groups) {
    let total = 0;
    for (const pg of groups || []) {
      total += 1 + (pg.children ? pg.children.length : 0);
    }
    return total;
  }

  function countServiceListeners(services) {
    let total = 0;
    for (const sg of services || []) {
      total += (sg.listeners || []).length;
    }
    return total;
  }

  function isObservedGroup(pg) {
    return pg.origin === "observed" || pg.lease.origin === "observed" || pg.lease.rangeStart === 0;
  }

  function trueConflicts(list) {
    return (list || []).filter(
      (c) => c.kind === "CROSS_PROJECT_SQUAT" || c.kind === "SPLIT_BIND_CONFLICT"
    );
  }

  function render() {
    if (!state) return;
    const { health, pool, activeProjects, idleProjects, services, otherListeners, events, systemPorts, config } = state;
    const conflicts = trueConflicts(state.conflicts);
    const guardOff = Boolean(config && config.guardMode === "off");

    $("daemon-dot").className = health.ok ? "status-dot online" : "status-dot offline";

    const summaryNode = $("status-summary");
    summaryNode.replaceChildren(
      document.createTextNode(`:${config.daemonPort} · ${pool.usedBlocks}/${pool.totalBlocks} blocks`)
    );
    if (conflicts.length > 0) {
      summaryNode.appendChild(document.createTextNode(" · "));
      summaryNode.appendChild(el("span", {
        class: "warn-text",
        text: `${conflicts.length} conflict${conflicts.length === 1 ? "" : "s"}`,
      }));
    } else if (guardOff || health.warningCount > 0) {
      summaryNode.appendChild(document.createTextNode(" · "));
      summaryNode.appendChild(el("span", {
        class: "warn-text",
        text: guardOff ? "guard off" : `${health.warningCount} conflict${health.warningCount === 1 ? "" : "s"}`,
      }));
    }

    // Subtle guard-off inline notice
    $("guard-off-notice").classList.toggle("hidden", !guardOff);

    // Conflicts (true CROSS_PROJECT_SQUAT / SPLIT_BIND_CONFLICT only)
    const conflictList = $("list-conflicts");
    conflictList.replaceChildren();
    $("count-conflicts").textContent = String(conflicts.length);
    if (conflicts.length > 0) {
      $("section-conflicts").classList.remove("hidden");
      for (const c of conflicts) {
        conflictList.appendChild(renderConflictRow(c));
      }
    } else {
      $("section-conflicts").classList.add("hidden");
    }

    // Active projects (leased + observed git repos/worktrees)
    const actList = $("list-active");
    actList.replaceChildren();
    $("count-active").textContent = String((activeProjects || []).length);
    if ((activeProjects || []).length === 0) {
      $("empty-active").classList.remove("hidden");
    } else {
      $("empty-active").classList.add("hidden");
      for (const pg of activeProjects) {
        actList.appendChild(renderProjectGroup(pg));
      }
    }

    // Services (quiet local infra — collapsed by default, zero warning styling)
    const svcList = $("list-services");
    svcList.replaceChildren();
    const svcCount = countServiceListeners(services);
    $("count-services").textContent = String(svcCount);
    if (svcCount > 0) {
      $("section-services").classList.remove("hidden");
      $("services-summary").textContent = `${(services || []).length} tool${(services || []).length === 1 ? "" : "s"}`;
      for (const sg of services) {
        for (const li of sg.listeners || []) {
          svcList.appendChild(renderServiceRow(sg, li));
        }
      }
    } else {
      $("section-services").classList.add("hidden");
      $("services-summary").textContent = "";
    }

    // Reserved (idle primary + nested idle worktrees)
    const idleList = $("list-idle");
    idleList.replaceChildren();
    const idleCount = countLeases(idleProjects);
    $("count-idle").textContent = String(idleCount);
    if (idleCount > 0) {
      $("idle-summary").textContent = `${idleCount} held offline`;
      for (const pg of idleProjects || []) {
        idleList.appendChild(renderIdleRow(pg, false));
        for (const ch of pg.children || []) {
          idleList.appendChild(renderIdleRow(ch, true));
        }
      }
    } else {
      $("idle-summary").textContent = "";
      idleList.appendChild(el("div", { class: "list-row muted-text", text: "No offline reservations." }));
    }

    // Other (miscellaneous non-repo, non-service listeners — below Reserved, collapsed by default)
    const otherList = $("list-other");
    otherList.replaceChildren();
    const otherCount = (otherListeners || []).length;
    $("count-other").textContent = String(otherCount);
    if (otherCount > 0) {
      $("section-other").classList.remove("hidden");
      for (const li of otherListeners) {
        otherList.appendChild(renderOtherRow(li));
      }
    } else {
      $("section-other").classList.add("hidden");
    }

    // System ports
    if (showSystem && (systemPorts || []).length > 0) {
      $("section-system").classList.remove("hidden");
      $("count-system").textContent = String(systemPorts.length);
      const sysList = $("list-system");
      sysList.replaceChildren();
      for (const li of systemPorts) {
        sysList.appendChild(el("div", { class: "list-row" }, [
          el("div", { class: "list-row-meta" }, [
            el("span", { class: "mono", text: `:${li.port}` }),
            el("span", { text: li.framework || li.command }),
            el("span", { class: "mono muted-text", text: `PID ${li.pid}` }),
          ]),
        ]));
      }
    } else {
      $("section-system").classList.add("hidden");
    }

    renderEvents(events || []);

    if ($("dialog-agents").open) {
      renderAgentsStatus();
    }
  }

  function conflictKindLabel(kind) {
    if (kind === "SPLIT_BIND_CONFLICT") return "Split bind";
    if (kind === "CROSS_PROJECT_SQUAT") return "Cross-project squat";
    return kind;
  }

  function renderConflictRow(c) {
    const ownerParts = [];
    if (c.expectedRange) ownerParts.push(`Leased ${c.expectedRange}`);
    if (c.detectedProjectName) ownerParts.push(c.detectedProjectName);
    const reasonText = c.message || ownerParts.join(" · ");
    const hasPid = Boolean(c.pid && c.pid > 0);

    return el("div", { class: "conflict-row" }, [
      el("div", { class: "conflict-info" }, [
        el("div", { class: "conflict-primary" }, [
          el("span", { class: "mono", text: `:${c.port}` }),
          el("span", { class: "conflict-kind", text: conflictKindLabel(c.kind) }),
          hasPid ? el("span", { class: "mono muted-text nowrap", text: `PID ${c.pid}` }) : null,
        ]),
        reasonText ? el("div", { class: "conflict-reason", text: reasonText }) : null,
      ]),
      hasPid
        ? el("div", { class: "conflict-actions" }, [
            el("button", {
              class: "btn btn-sm btn-ghost-danger",
              type: "button",
              text: "Terminate",
              "aria-label": `Terminate PID ${c.pid} on port ${c.port}`,
              onClick: () => openKillDialog({
                port: c.port,
                pid: c.pid,
                command: c.detectedProjectName || `PID ${c.pid}`,
                args: c.message || `${c.kind} on :${c.port}`,
              }),
            }),
          ])
        : null,
    ]);
  }

  async function pinBlock(lease) {
    try {
      const resp = await apiJSON("/api/projects/claim", {
        method: "POST",
        body: JSON.stringify({
          project_path: lease.worktreePath,
          actor: "ui",
        }),
      });
      showToast(`Pinned ${resp.range_start}–${resp.range_end} for ${resp.project_name}`);
      loadState(true);
    } catch (err) {
      showToast(err.message);
    }
  }

  async function stopGroup(pg) {
    const body = { actor: "ui" };
    if (pg.lease.worktreePath) body.project_path = pg.lease.worktreePath;
    const isObs = isObservedGroup(pg);
    const endpoint = isObs
      ? "/api/projects/stop"
      : `/api/projects/${encodeURIComponent(pg.lease.id)}/stop`;
    try {
      const res = await apiJSON(endpoint, {
        method: "POST",
        body: JSON.stringify(body),
      });
      showToast(res.summary || "Stopped");
      loadState(true);
    } catch (err) {
      showToast(err.message);
    }
  }

  function renderGroupTitleBadge(pg, isWorktree) {
    const observed = isObservedGroup(pg);
    const labelName = isWorktree ? (pg.lease.branch || "branch") : pg.lease.name;
    if (observed) {
      return el("span", { class: "observed-label", text: "Observed" });
    }
    const rangeText = `${pg.lease.rangeStart}–${pg.lease.rangeEnd}`;
    return el("button", {
      class: "range-btn",
      type: "button",
      title: `Copy range ${rangeText}`,
      "aria-label": isWorktree
        ? `Copy range ${rangeText} for worktree ${labelName}`
        : `Copy range ${rangeText} for ${labelName}`,
      text: rangeText,
      onClick: () => copyText(rangeText, `Copied ${rangeText}`),
    });
  }

  function renderProjectGroup(pg) {
    const { lease, slots, children } = pg;
    const observed = isObservedGroup(pg);
    const rangeText = `${lease.rangeStart}–${lease.rangeEnd}`;

    const actions = [];
    if (observed) {
      actions.push(el("button", {
        class: "btn btn-sm btn-quiet",
        type: "button",
        text: "Pin block",
        "aria-label": `Pin port block for ${lease.name}`,
        onClick: () => pinBlock(lease),
      }));
    } else {
      actions.push(el("button", {
        class: "btn btn-icon",
        type: "button",
        title: lease.locked ? "Unlock reservation" : "Lock reservation",
        "aria-label": lease.locked ? `Unlock ${lease.name} ${rangeText}` : `Lock ${lease.name} ${rangeText}`,
        "aria-pressed": String(Boolean(lease.locked)),
        onClick: async () => {
          try {
            await apiJSON(`/api/projects/${encodeURIComponent(lease.id)}/lock`, {
              method: "POST",
              body: JSON.stringify({ locked: !lease.locked }),
            });
            loadState(false);
          } catch (err) {
            showToast(err.message);
          }
        },
      }, [icon(lease.locked ? "lock" : "unlock")]));
    }

    if (pg.liveCount > 0) {
      actions.push(el("button", {
        class: "btn btn-sm btn-ghost-danger",
        type: "button",
        text: "Stop",
        "aria-label": `Stop all listeners for ${lease.name}`,
        onClick: () => stopGroup(pg),
      }));
    }

    const group = el("div", { class: "surface-group" }, [
      el("div", { class: "group-head" }, [
        el("div", { class: "group-title" }, [
          el("span", { class: "project-name", text: lease.name, title: lease.worktreePath }),
          lease.branch ? el("span", { class: "branch-label", text: lease.branch }) : null,
          renderGroupTitleBadge(pg, false),
        ]),
        el("div", { class: "group-actions" }, actions),
      ]),
      renderSlots(pg, slots, false),
    ]);

    for (const ch of children || []) {
      const chObserved = isObservedGroup(ch);
      const chActions = [];
      if (chObserved) {
        chActions.push(el("button", {
          class: "btn btn-sm btn-quiet",
          type: "button",
          text: "Pin block",
          "aria-label": `Pin port block for worktree ${ch.lease.branch || ch.lease.name}`,
          onClick: () => pinBlock(ch.lease),
        }));
      }
      if (ch.liveCount > 0) {
        chActions.push(el("button", {
          class: "btn btn-sm btn-ghost-danger",
          type: "button",
          text: "Stop",
          "aria-label": `Stop worktree ${ch.lease.branch || ch.lease.name}`,
          onClick: () => stopGroup(ch),
        }));
      }

      group.appendChild(el("div", { class: "worktree-subhead" }, [
        el("div", { class: "group-title" }, [
          el("span", { class: "muted-text", text: "Worktree" }),
          el("span", { class: "branch-label", text: ch.lease.branch || "branch" }),
          renderGroupTitleBadge(ch, true),
        ]),
        chActions.length > 0 ? el("div", { class: "group-actions" }, chActions) : null,
      ]));
      group.appendChild(renderSlots(ch, ch.slots, true));
    }

    return group;
  }

  function renderSlots(pg, slots, isWorktree) {
    const { lease } = pg;
    const isObs = isObservedGroup(pg);
    const list = el("div", { class: "slot-list" });
    for (const sl of slots || []) {
      const isLive = sl.status === "live" && sl.listener;
      const metaChildren = [
        el("span", { class: `dot-inline ${isLive ? "live" : "reserved"}`, "aria-hidden": "true" }),
      ];
      if (isLive) {
        metaChildren.push(el("span", {
          class: "slot-proc",
          text: `${sl.listener.framework || sl.listener.command} ${sl.listener.pid}`,
        }));
        if (sl.driftNote) {
          metaChildren.push(el("span", {
            class: "drift-note",
            text: `· ${sl.driftNote}`,
            title: sl.driftNote,
          }));
        }
        if (sl.squattedBy) {
          metaChildren.push(el("span", {
            class: "squat-note",
            text: `· squat: ${sl.squattedBy}`,
          }));
        }
      } else {
        metaChildren.push(document.createTextNode("reserved"));
        if (sl.driftNote) {
          metaChildren.push(el("span", {
            class: "drift-note",
            text: `· ${sl.driftNote}`,
            title: sl.driftNote,
          }));
        }
      }

      const actions = [];
      if (isLive) {
        actions.push(el("a", {
          class: "btn btn-icon",
          href: sl.url,
          target: "_blank",
          rel: "noopener",
          title: `Open ${sl.url}`,
          "aria-label": `Open ${sl.url}`,
        }, [icon("external")]));
      }
      actions.push(el("button", {
        class: "btn btn-icon",
        type: "button",
        title: `Copy ${sl.url}`,
        "aria-label": `Copy ${sl.url}`,
        onClick: () => copyText(sl.url, `Copied ${sl.url}`),
      }, [icon("copy")]));
      if (isLive) {
        actions.push(el("button", {
          class: "btn btn-icon btn-ghost-danger",
          type: "button",
          title: `Stop ${sl.name} (:${sl.port})`,
          "aria-label": `Stop ${sl.name} on port ${sl.port}`,
          onClick: async () => {
            try {
              const endpoint = isObs
                ? "/api/projects/stop"
                : `/api/projects/${encodeURIComponent(lease.id)}/stop`;
              const body = isObs
                ? { project_path: lease.worktreePath, slot: sl.name, actor: "ui" }
                : { slot: sl.name, actor: "ui" };
              const res = await apiJSON(endpoint, {
                method: "POST",
                body: JSON.stringify(body),
              });
              showToast(res.summary || `Stopped ${sl.name}`);
              loadState(true);
            } catch (err) {
              showToast(err.message);
            }
          },
        }, [icon("stop")]));
      }

      list.appendChild(el("div", { class: `slot-row${isWorktree ? " worktree-slot" : ""}` }, [
        el("span", { class: "slot-name", text: sl.name }),
        el("button", {
          class: "slot-port",
          type: "button",
          title: `Copy ${sl.url}`,
          "aria-label": `Copy port ${sl.port} URL`,
          text: `:${sl.port}`,
          onClick: () => copyText(sl.url, `Copied ${sl.url}`),
        }),
        el("div", { class: "slot-meta" }, metaChildren),
        el("div", { class: "slot-actions" }, actions),
      ]));
    }
    return list;
  }

  function renderServiceRow(sg, li) {
    return el("div", { class: "list-row" }, [
      el("div", { class: "list-row-meta" }, [
        el("span", { class: "mono", text: `:${li.port}` }),
        el("span", { text: sg.name || li.framework || li.command }),
        sg.category ? el("span", { class: "muted-text", text: sg.category }) : null,
        el("span", { class: "mono muted-text nowrap", text: `PID ${li.pid}` }),
      ]),
    ]);
  }

  function renderOtherRow(li) {
    return el("div", { class: "list-row" }, [
      el("div", { class: "list-row-meta" }, [
        el("span", { class: "mono", text: `:${li.port}` }),
        el("span", { text: li.framework || li.command }),
        el("span", { class: "mono muted-text nowrap", text: `PID ${li.pid}` }),
      ]),
      el("button", {
        class: "btn btn-sm btn-ghost-danger",
        type: "button",
        text: "Terminate",
        "aria-label": `Terminate ${li.framework || li.command} PID ${li.pid} on port ${li.port}`,
        onClick: () => openKillDialog(li),
      }),
    ]);
  }

  function renderIdleRow(pg, isChild) {
    const { lease } = pg;
    const rangeText = `${lease.rangeStart}–${lease.rangeEnd}`;
    return el("div", { class: `list-row${isChild ? " list-row-child" : ""}` }, [
      el("div", { class: "list-row-meta" }, [
        isChild
          ? el("span", { class: "muted-text", text: "Worktree" })
          : el("span", { class: "project-name", text: lease.name, title: lease.worktreePath }),
        lease.branch ? el("span", { class: "branch-label", text: lease.branch }) : null,
        el("span", { class: "mono muted-text", text: rangeText }),
        el("span", { class: "muted-text", text: relativeTime(lease.lastActiveAt) }),
      ]),
      el("div", { class: "group-actions" }, [
        el("button", {
          class: "btn btn-icon",
          type: "button",
          title: lease.locked ? "Unlock reservation" : "Lock reservation",
          "aria-label": lease.locked ? `Unlock ${lease.name} ${rangeText}` : `Lock ${lease.name} ${rangeText}`,
          "aria-pressed": String(Boolean(lease.locked)),
          onClick: async () => {
            try {
              await apiJSON(`/api/projects/${encodeURIComponent(lease.id)}/lock`, {
                method: "POST",
                body: JSON.stringify({ locked: !lease.locked }),
              });
              loadState(false);
            } catch (err) {
              showToast(err.message);
            }
          },
        }, [icon(lease.locked ? "lock" : "unlock")]),
        el("button", {
          class: "btn btn-sm btn-ghost-danger",
          type: "button",
          disabled: lease.locked,
          text: "Release",
          "aria-label": `Release ${lease.name} ${rangeText}`,
          onClick: async () => {
            try {
              const res = await apiJSON(`/api/projects/${encodeURIComponent(lease.id)}/release`, {
                method: "POST",
                body: JSON.stringify({ actor: "ui" }),
              });
              showToast(res.summary);
              loadState(false);
            } catch (err) {
              showToast(err.message);
            }
          },
        }),
      ]),
    ]);
  }

  function eventMeta(kind) {
    switch (kind) {
      case "LEASE_GRANTED": return ["Granted", "ev-granted"];
      case "LEASE_RETURNED": return ["Returned", "ev-returned"];
      case "LEASE_RELEASED": return ["Released", "ev-released"];
      case "GUARD_BLOCKED": return ["Blocked", "ev-blocked"];
      case "GUARD_WARNED": return ["Warned", "ev-warned"];
      case "GUARD_FAIL_OPEN": return ["Fail-open", "ev-warned"];
      case "DRIFT_DETECTED": return ["Drift", "ev-drift"];
      case "PROJECT_STOPPED": return ["Stopped", "ev-stopped"];
      case "PORT_ADOPTED": return ["Adopted", "ev-adopted"];
      default: return [kind.replace(/_/g, " ").toLowerCase(), "ev-inspected"];
    }
  }

  function renderEvents(events) {
    const list = $("list-events");
    list.replaceChildren();
    const filtered = events.filter((ev) => {
      if (eventFilter === "ALL") return true;
      if (eventFilter === "BLOCKED") {
        return ev.kind === "GUARD_BLOCKED" || ev.kind === "GUARD_WARNED" || ev.kind === "GUARD_FAIL_OPEN";
      }
      if (eventFilter === "GRANTED") {
        return ev.kind === "LEASE_GRANTED" || ev.kind === "LEASE_RETURNED" || ev.kind === "PORT_ADOPTED";
      }
      if (eventFilter === "DRIFT") return ev.kind === "DRIFT_DETECTED";
      if (eventFilter === "STOPPED") return ev.kind === "PROJECT_STOPPED" || ev.kind === "LEASE_RELEASED";
      return true;
    }).slice(0, 40);

    if (filtered.length === 0) {
      list.appendChild(el("div", { class: "list-row muted-text", text: "No activity recorded." }));
      return;
    }

    for (const ev of filtered) {
      const [label, cls] = eventMeta(ev.kind);
      const isExpanded = expandedEvents.has(ev.id);
      const detailID = `ev-detail-${ev.id}`;
      const details = el("pre", {
        id: detailID,
        class: isExpanded ? "event-details" : "event-details hidden",
        text: JSON.stringify({
          actor: ev.actor,
          agent: ev.agentName || undefined,
          lease: ev.leaseId || undefined,
          port: ev.port || undefined,
          details: ev.details || undefined,
        }, null, 2),
      });
      const toggleBtn = el("button", {
        class: "event-toggle",
        type: "button",
        "aria-expanded": String(isExpanded),
        "aria-controls": detailID,
      }, [
        el("span", { class: "mono ev-time", text: formatTimeShort(ev.timestamp) }),
        el("span", { class: `ev-kind ${cls}`, text: label }),
        el("span", { class: "event-summary", text: ev.summary }),
      ]);
      const item = el("div", { class: isExpanded ? "event-item expanded" : "event-item" }, [toggleBtn, details]);
      toggleBtn.addEventListener("click", () => {
        const nowHidden = details.classList.toggle("hidden");
        const nowExpanded = !nowHidden;
        item.classList.toggle("expanded", nowExpanded);
        toggleBtn.setAttribute("aria-expanded", String(nowExpanded));
        if (nowExpanded) expandedEvents.add(ev.id);
        else expandedEvents.delete(ev.id);
      });
      list.appendChild(item);
    }
  }

  function agentDisplayName(agent) {
    if (agent === "claude-code") return "Claude Code";
    return agent;
  }

  function renderAgentsStatus() {
    const list = $("agents-status-list");
    list.replaceChildren();
    const agents = (state && state.agents) || [];
    if (agents.length === 0) {
      list.appendChild(el("div", { class: "agent-row" }, [
        el("div", { class: "agent-info" }, [
          el("span", { class: "agent-name", text: "Claude Code" }),
          el("span", { class: "agent-detail", text: "Status unavailable — run port-authority install claude or check the menu-bar app." }),
        ]),
        el("span", { class: "agent-state disconnected", text: "Unknown" }),
      ]));
      return;
    }

    for (const a of agents) {
      const mcp = Boolean(a.mcpConfigured);
      const hooks = Boolean(a.hooksConfigured);
      let statusLabel = "Not connected";
      let statusClass = "disconnected";
      if (mcp && hooks) {
        statusLabel = "Connected";
        statusClass = "connected";
      } else if (mcp || hooks) {
        statusLabel = "Partial";
        statusClass = "partial";
      }

      const parts = [
        `MCP: ${mcp ? "connected" : "off"}`,
        `Hooks: ${hooks ? "connected" : "off"}`,
      ];
      const infoChildren = [
        el("span", { class: "agent-name", text: agentDisplayName(a.agent) }),
        el("span", { class: "agent-detail", text: parts.join(" · ") }),
      ];
      if (a.binaryPath) {
        infoChildren.push(el("span", { class: "agent-detail mono", text: a.binaryPath }));
      }
      if (a.details) {
        infoChildren.push(el("span", { class: "agent-detail", text: a.details }));
      }

      list.appendChild(el("div", { class: "agent-row" }, [
        el("div", { class: "agent-info" }, infoChildren),
        el("span", { class: `agent-state ${statusClass}`, text: statusLabel }),
      ]));
    }
  }

  function openKillDialog(li) {
    pendingKill = li;
    $("kill-summary").textContent = `Terminate PID ${li.pid} (${li.framework || li.command}) listening on port :${li.port}?`;
    $("kill-args").textContent = li.args || li.command;
    $("dialog-kill").showModal();
  }

  function openSettingsDialog() {
    if (!state) return;
    const c = state.config;
    $("cfg-pool-start").value = c.poolStart;
    $("cfg-pool-end").value = c.poolEnd;
    $("cfg-block-size").value = c.defaultBlockSize;
    $("cfg-guard-mode").value = c.guardMode;
    $("cfg-launch-mode").value = c.launchGuardMode;
    $("cfg-auto-contracts").checked = Boolean(c.autoWriteContracts);
    $("cfg-show-system").checked = showSystem;
    $("dialog-settings").showModal();
  }

  // Fallback light-dismiss for Safari / WKWebView versions lacking <dialog closedby>.
  if (!("closedBy" in HTMLDialogElement.prototype)) {
    const isOutside = (e, dialog) => {
      const r = dialog.getBoundingClientRect();
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
    };
    document.querySelectorAll('dialog[closedby="any"]').forEach((dialog) => {
      let pressedOutside = false;
      dialog.addEventListener("pointerdown", (e) => { pressedOutside = isOutside(e, dialog); });
      dialog.addEventListener("pointerup", (e) => {
        if (pressedOutside && isOutside(e, dialog)) dialog.close();
      });
    });
  }

  // Controls
  $("btn-refresh").addEventListener("click", () => loadState(true));
  $("btn-reserve").addEventListener("click", () => {
    $("reserve-error").classList.add("hidden");
    $("dialog-reserve").showModal();
  });
  $("empty-reserve-link").addEventListener("click", () => {
    $("reserve-error").classList.add("hidden");
    $("dialog-reserve").showModal();
  });
  $("btn-agents").addEventListener("click", () => {
    renderAgentsStatus();
    $("dialog-agents").showModal();
  });
  $("btn-settings").addEventListener("click", openSettingsDialog);
  $("notice-open-settings").addEventListener("click", openSettingsDialog);

  document.querySelectorAll("[data-close]").forEach((btn) => {
    btn.addEventListener("click", () => $(btn.getAttribute("data-close")).close());
  });

  $("form-reserve").addEventListener("submit", async (e) => {
    e.preventDefault();
    const errBox = $("reserve-error");
    errBox.classList.add("hidden");
    const path = $("reserve-path").value.trim();
    const services = $("reserve-services").value.split(",").map((s) => s.trim()).filter(Boolean);
    const size = parseInt($("reserve-size").value, 10) || 10;
    const writeContracts = $("reserve-contracts").checked;
    try {
      const resp = await apiJSON("/api/projects/claim", {
        method: "POST",
        body: JSON.stringify({
          project_path: path,
          services,
          range_size: size,
          write_contracts: writeContracts,
          actor: "ui",
        }),
      });
      $("dialog-reserve").close();
      $("reserve-path").value = "";
      showToast(`Reserved ${resp.range_start}–${resp.range_end} for ${resp.project_name}`);
      loadState(true);
    } catch (err) {
      errBox.textContent = err.message;
      errBox.classList.remove("hidden");
    }
  });

  $("form-settings").addEventListener("submit", async (e) => {
    e.preventDefault();
    showSystem = $("cfg-show-system").checked;
    localStorage.setItem("pa_show_system", showSystem ? "1" : "0");
    try {
      await apiJSON("/api/config", {
        method: "PATCH",
        body: JSON.stringify({
          poolStart: parseInt($("cfg-pool-start").value, 10),
          poolEnd: parseInt($("cfg-pool-end").value, 10),
          defaultBlockSize: parseInt($("cfg-block-size").value, 10),
          guardMode: $("cfg-guard-mode").value,
          launchGuardMode: $("cfg-launch-mode").value,
          autoWriteContracts: $("cfg-auto-contracts").checked,
        }),
      });
      $("dialog-settings").close();
      showToast("Settings saved");
      loadState(true);
    } catch (err) {
      showToast(err.message);
    }
  });

  $("confirm-kill-btn").addEventListener("click", async () => {
    if (!pendingKill) return;
    const target = pendingKill;
    pendingKill = null;
    try {
      await apiJSON(`/api/ports/${target.port}/kill`, {
        method: "POST",
        body: JSON.stringify({ pid: target.pid, signal: "SIGTERM", actor: "ui" }),
      });
      $("dialog-kill").close();
      showToast(`Sent SIGTERM to PID ${target.pid}`);
      loadState(true);
    } catch (err) {
      $("dialog-kill").close();
      showToast(err.message);
    }
  });

  $("copy-install-claude").addEventListener("click", () => {
    copyText($("cmd-install-claude").textContent, "Install command copied");
  });
  $("copy-uninstall-claude").addEventListener("click", () => {
    copyText($("cmd-uninstall-claude").textContent, "Uninstall command copied");
  });

  $("toggle-services").addEventListener("click", () => {
    servicesExpanded = !servicesExpanded;
    setChevron("arrow-services", servicesExpanded);
    $("list-services").classList.toggle("hidden", !servicesExpanded);
    $("toggle-services").setAttribute("aria-expanded", String(servicesExpanded));
  });

  $("toggle-idle").addEventListener("click", () => {
    idleExpanded = !idleExpanded;
    setChevron("arrow-idle", idleExpanded);
    $("list-idle").classList.toggle("hidden", !idleExpanded);
    $("toggle-idle").setAttribute("aria-expanded", String(idleExpanded));
  });

  $("toggle-other").addEventListener("click", () => {
    otherExpanded = !otherExpanded;
    setChevron("arrow-other", otherExpanded);
    $("list-other").classList.toggle("hidden", !otherExpanded);
    $("toggle-other").setAttribute("aria-expanded", String(otherExpanded));
  });

  $("toggle-system").addEventListener("click", () => {
    systemExpanded = !systemExpanded;
    setChevron("arrow-system", systemExpanded);
    $("list-system").classList.toggle("hidden", !systemExpanded);
    $("toggle-system").setAttribute("aria-expanded", String(systemExpanded));
  });

  $("toggle-events").addEventListener("click", () => {
    eventsExpanded = !eventsExpanded;
    setChevron("arrow-events", eventsExpanded);
    $("list-events").classList.toggle("hidden", !eventsExpanded);
    $("toggle-events").setAttribute("aria-expanded", String(eventsExpanded));
  });

  $("event-filters").addEventListener("click", (e) => {
    const btn = e.target.closest(".filter-btn");
    if (!btn) return;
    eventFilter = btn.getAttribute("data-filter");
    document.querySelectorAll("#event-filters .filter-btn").forEach((c) => {
      const active = c === btn;
      c.classList.toggle("active", active);
      c.setAttribute("aria-pressed", String(active));
    });
    if (state) renderEvents(state.events || []);
  });

  // Exposed for macOS WKWebView popover refresh without reloading the document.
  window.paRefresh = () => loadState(true);

  hydrateStaticIcons();
  loadState(true);
  connectSSE();
})();
