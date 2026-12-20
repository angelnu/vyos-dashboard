/* VyOS dashboard frontend: fetches /api/status and renders it.
   All values are written with textContent - the router data is untrusted. */
"use strict";

var refreshTimer = null;
var nextRefresh = 0;

var lastData = null;            // last /api/status payload
var throughputRange = "1h";     // selected throughput range
var lastThroughput = null;      // last /api/throughput payload
var clientSort = { key: "", dir: 1 }; // connected-clients sort state

var SERIES_COLORS = ["#58a6ff", "#d29922", "#3fb950", "#a371f7", "#f85149", "#39c5cf"];

function $(id) { return document.getElementById(id); }

function setText(id, value) {
  var el = $(id);
  if (!el) { return; }
  el.textContent = (value === undefined || value === null || value === "") ? "\u2013" : String(value);
}

function fmtBytes(n, accounted) {
  if (!accounted) { return ""; }
  if (!n) { return "0"; }
  var units = ["B", "KiB", "MiB", "GiB", "TiB"];
  var v = n, i = 0;
  while (v >= 1024 && i < units.length - 1) { v = v / 1024; i++; }
  return (i === 0 ? v : v.toFixed(1)) + " " + units[i];
}

function fmtDuration(seconds) {
  if (!seconds || seconds < 0) { return ""; }
  var d = Math.floor(seconds / 86400);
  var h = Math.floor((seconds % 86400) / 3600);
  var m = Math.floor((seconds % 3600) / 60);
  var s = seconds % 60;
  if (d > 0) { return d + "d " + h + "h " + m + "m"; }
  if (h > 0) { return h + "h " + m + "m " + s + "s"; }
  if (m > 0) { return m + "m " + s + "s"; }
  return s + "s";
}

function fmtTime(iso) {
  if (!iso) { return "\u2013"; }
  var d = new Date(iso);
  if (isNaN(d.getTime())) { return iso; }
  return d.toISOString().replace("T", " ").replace("Z", "").slice(0, 19);
}

/* wanClass returns the colour variant of an uplink label: the configured
   uplinks take turns, so the first one is blue, the second amber and so on. A
   label that is not a configured uplink (an unconfigured "unknown <ip>") stays
   uncoloured. */
function wanClass(label, uplinks) {
  var list = uplinks || [];
  for (var i = 0; i < list.length; i++) {
    if (list[i].label === label) { return i % 2 === 0 ? "wan-a" : "wan-b"; }
  }
  return "";
}

function clear(el) { while (el && el.firstChild) { el.removeChild(el.firstChild); } }

function td(text, className) {
  var cell = document.createElement("td");
  if (className) { cell.className = className; }
  cell.textContent = (text === undefined || text === null) ? "" : String(text);
  return cell;
}

function row(cells) {
  var tr = document.createElement("tr");
  cells.forEach(function (c) { tr.appendChild(c); });
  return tr;
}

function colspanCell(text, span) {
  var cell = document.createElement("td");
  cell.className = "empty";
  cell.colSpan = span;
  cell.textContent = text;
  return cell;
}

function renderActiveWan(data) {
  var wan = data.activeWan;
  var nameEl = $("wan-name");
  nameEl.className = "wan-name " + (wan ? wanClass(wan.name, data.uplinks) : "");
  setText("wan-name", wan ? wan.name : "no default route");
  if (!wan) {
    ["wan-nexthop", "wan-prefix", "wan-iface", "wan-protocol", "wan-router", "wan-age"].forEach(function (id) { setText(id, ""); });
    $("wan-badge").className = "badge";
    setText("wan-badge", "\u2013");
    return;
  }
  setText("wan-nexthop", wan.nextHop);
  setText("wan-prefix", wan.prefix);
  setText("wan-iface", wan.interface);
  setText("wan-protocol", wan.protocol);
  setText("wan-router", wan.router);
  setText("wan-age", wan.ageKnown ? fmtDuration(wan.routeAgeSeconds) : "unknown");
  var badge = $("wan-badge");
  var switched = data.lastSwitch && data.lastSwitch.to === wan.name;
  badge.className = "badge" + (switched ? " switched" : "");
  badge.textContent = switched ? "switched" : "stable";
}

function renderFailover(data) {
  var last = $("last-switch");
  var history = data.history || [];
  if (data.lastSwitch) {
    last.className = "last-switch switched";
    last.textContent = "last switch: " + fmtTime(data.lastSwitch.time) + " UTC  " +
      data.lastSwitch.from + " \u2192 " + data.lastSwitch.to +
      " (via " + data.lastSwitch.router + ")";
  } else if (history.length > 0) {
    last.className = "last-switch";
    last.textContent = "no failover observed \u2014 active WAN " + history[0].to +
      " since " + fmtTime(history[0].time) + " UTC";
  } else {
    last.className = "last-switch";
    last.textContent = "no failover observed yet";
  }

  var timeline = $("timeline");
  clear(timeline);
  var recent = history.slice(0, 25).slice().reverse();
  var newest = 0, oldest = 0;
  if (recent.length > 1) {
    newest = new Date(recent[recent.length - 1].time).getTime();
    oldest = new Date(recent[0].time).getTime();
  }
  recent.forEach(function (ev) {
    var mark = document.createElement("span");
    var t = new Date(ev.time).getTime();
    var pct = (newest === oldest || recent.length < 2) ? 50 : ((t - oldest) / (newest - oldest)) * 100;
    mark.className = "mark " + wanClass(ev.to, data.uplinks);
    mark.style.left = pct + "%";
    mark.title = fmtTime(ev.time) + " UTC: " + (ev.from || "start") + " \u2192 " + ev.to;
    timeline.appendChild(mark);
  });
  if (recent.length > 0) {
    clear($("timeline-axis"));
    var a = document.createElement("span");
    var b = document.createElement("span");
    a.textContent = fmtTime(recent[0].time);
    b.textContent = fmtTime(recent[recent.length - 1].time);
    $("timeline-axis").appendChild(a);
    $("timeline-axis").appendChild(b);
  } else {
    clear($("timeline-axis"));
  }

  var tbody = $("history-table").querySelector("tbody");
  clear(tbody);
  if (history.length === 0) {
    tbody.appendChild(row([colspanCell("no failover observed since the dashboard started", 4)]));
    return;
  }
  history.slice(0, 20).forEach(function (ev) {
    tbody.appendChild(row([
      td(fmtTime(ev.time), "mono"),
      td(ev.from || "start", "mono"),
      td(ev.to, "mono"),
      td(ev.router, "mono")
    ]));
  });
}

function renderRouters(data) {
  var container = $("routers");
  clear(container);
  (data.routers || []).forEach(function (r) {
    var card = document.createElement("article");
    card.className = "card";

    var head = document.createElement("div");
    head.className = "router-head";
    var left = document.createElement("div");
    var name = document.createElement("div");
    name.className = "name";
    name.textContent = r.name;
    var host = document.createElement("div");
    host.className = "host";
    host.textContent = (r.ok ? (r.hostname || "?") + " \u00b7 " + (r.version || "?") : r.url);
    left.appendChild(name);
    left.appendChild(host);
    var vrrp = document.createElement("span");
    vrrp.className = "pill " + (r.vrrp === "MASTER" ? "up" : "down");
    vrrp.textContent = r.vrrp ? "VRRP " + r.vrrp : "VRRP \u2013";
    head.appendChild(left);
    head.appendChild(vrrp);
    card.appendChild(head);

    if (!r.ok) {
      var err = document.createElement("div");
      err.className = "router-err";
      err.textContent = "unreachable: " + (r.error || "unknown error");
      card.appendChild(err);
      container.appendChild(card);
      return;
    }

    var dl = document.createElement("dl");
    dl.className = "kv";
    var pairs = [
      ["URL", r.url],
      ["Active WAN", r.wan ? r.wan.name + " via " + r.wan.nextHop : "no default route"],
      ["Default route", r.wan ? r.wan.prefix + " on " + (r.wan.interface || "?") + " (" + r.wan.protocol + ")" : ""],
      ["Route age", r.wan && r.wan.ageKnown ? fmtDuration(r.wan.routeAgeSeconds) : "unknown"],
      ["Flows", String(r.flows)],
      ["Last poll", fmtTime(r.lastPoll) + " UTC"]
    ];
    pairs.forEach(function (p) {
      var dt = document.createElement("dt");
      dt.textContent = p[0];
      var dd = document.createElement("dd");
      dd.textContent = p[1];
      dl.appendChild(dt);
      dl.appendChild(dd);
    });
    card.appendChild(dl);

    (r.warnings || []).forEach(function (w) {
      var line = document.createElement("div");
      line.className = "warn-line";
      line.textContent = w;
      card.appendChild(line);
    });

    if ((r.interfaces || []).length) {
      var wrap = document.createElement("div");
      wrap.className = "ifaces";
      var table = document.createElement("table");
      table.className = "table compact";
      var thead = document.createElement("thead");
      thead.appendChild(row([
        th("Interface"), th("Address"), th("State"), th("Description"), th("RX"), th("TX")
      ]));
      table.appendChild(thead);
      var tbody = document.createElement("tbody");
      r.interfaces.forEach(function (it) {
        var stateCell = td(it.state, "mono");
        var pill = document.createElement("span");
        pill.className = "pill " + (it.up ? "up" : "down");
        pill.textContent = it.state || (it.up ? "u/u" : "down");
        clear(stateCell);
        stateCell.appendChild(pill);
        tbody.appendChild(row([
          td(it.name, "mono"),
          td(it.address, "mono"),
          stateCell,
          td(it.description),
          td(fmtBytes(it.rxBytes, true), "num"),
          td(fmtBytes(it.txBytes, true), "num")
        ]));
      });
      table.appendChild(tbody);
      wrap.appendChild(table);
      card.appendChild(wrap);
    }

    container.appendChild(card);
  });
}

function th(text) {
  var el = document.createElement("th");
  el.textContent = text;
  return el;
}

function renderClients(data) {
  var tbody = $("clients-table").querySelector("tbody");
  clear(tbody);
  var accounted = data.bytesAccounted;
  var clients = sortClients(data.clients || [], clientSort);
  updateSortIndicators();
  $("clients-hint").textContent = accounted
    ? clients.length + " client(s), traffic from conntrack accounting"
    : clients.length + " client(s), byte counters are disabled on the router (nf_conntrack_acct=0) - flows are shown instead";

  if (clients.length === 0) {
    tbody.appendChild(row([colspanCell("no clients reported", 9)]));
    return;
  }
  clients.forEach(function (c) {
    var lease = c.leased
      ? (c.state || "leased") + (c.remaining ? " \u00b7 " + c.remaining + " left" : "")
      : "no lease";
    var protos = (c.protocols || []).map(function (p) { return p.protocol + " " + p.count; }).join(", ");
    tbody.appendChild(row([
      td(c.ip, "mono"),
      td(c.hostname),
      td(c.mac, "mono"),
      td(lease),
      td(c.flows, "num"),
      td(fmtBytes(c.origBytes, accounted), "num"),
      td(fmtBytes(c.replyBytes, accounted), "num"),
      td(fmtBytes(clientTotal(c), accounted), "num"),
      td(protos, "lo")
    ]));
  });
}

/* clientTotal is the total traffic of a client: everything it sent plus
   everything it received. */
function clientTotal(c) {
  return (c.origBytes || 0) + (c.replyBytes || 0);
}

function render(data) {
  lastData = data;
  setText("state-line", data.ready ? "live" : "waiting for first poll");
  setText("updated-line", "last update: " + fmtTime(data.generatedAt) + " UTC");
  $("router-summary").textContent = (data.routers || []).map(function (r) {
    return r.name + " " + (r.ok ? "\u2713" : "\u2717");
  }).join("  ");

  var dot = $("health-dot");
  var ok = (data.routers || []).every(function (r) { return r.ok; });
  dot.className = "dot " + (data.ready ? (ok ? "live" : "stale") : "dead");

  renderActiveWan(data);
  renderFailover(data);
  renderLatency(data);
  renderTunnels(data);
  renderRouters(data);
  renderClients(data);
  renderThroughputChart();
}

function schedule() {
  if (refreshTimer) { clearTimeout(refreshTimer); }
  var interval = nextRefresh > 0 ? nextRefresh : 15000;
  refreshTimer = setTimeout(fetchStatus, interval);
}

function fetchStatus() {
  fetch("/api/status", { headers: { "Accept": "application/json" }, cache: "no-store" })
    .then(function (res) {
      if (!res.ok) { throw new Error("HTTP " + res.status); }
      return res.json();
    })
    .then(function (data) {
      render(data);
      fetchThroughput();
      var ms = 15000;
      if (data.pollInterval) {
        var m = /^([0-9.]+)(ms|s|m|h)$/.exec(data.pollInterval);
        if (m) {
          var v = parseFloat(m[1]);
          var unit = m[2];
          if (unit === "ms") { ms = v; }
          else if (unit === "s") { ms = v * 1000; }
          else if (unit === "m") { ms = v * 60000; }
          else { ms = v * 3600000; }
        }
      }
      nextRefresh = Math.max(ms, 2000);
      startCountdown(nextRefresh);
      schedule();
    })
    .catch(function (err) {
      $("health-dot").className = "dot dead";
      setText("state-line", "status request failed: " + err.message);
      nextRefresh = 10000;
      startCountdown(nextRefresh);
      schedule();
    });
}

function startCountdown(ms) {
  var deadline = Date.now() + ms;
  if (window.countdownTimer) { clearInterval(window.countdownTimer); }
  window.countdownTimer = setInterval(function () {
    var left = Math.round((deadline - Date.now()) / 1000);
    if (left < 0) { left = 0; }
    setText("countdown-line", "refresh in " + left + "s");
    if (left === 0) { clearInterval(window.countdownTimer); }
  }, 1000);
}

document.addEventListener("visibilitychange", function () {
  if (!document.hidden) { fetchStatus(); }
});

/* ------------------------------------------------------------------ */
/* WAN throughput chart (hand-rolled SVG, no external library)         */
/* ------------------------------------------------------------------ */

var SVGNS = "http://www.w3.org/2000/svg";

function svgEl(name, attrs) {
  var el = document.createElementNS(SVGNS, name);
  if (attrs) { Object.keys(attrs).forEach(function (k) { el.setAttribute(k, attrs[k]); }); }
  return el;
}

function fmtRate(bps) {
  if (!bps || bps <= 0) { return "0 B/s"; }
  var units = ["B/s", "KiB/s", "MiB/s", "GiB/s", "TiB/s"];
  var v = bps, i = 0;
  while (v >= 1024 && i < units.length - 1) { v = v / 1024; i++; }
  return (i === 0 ? Math.round(v) : v.toFixed(1)) + " " + units[i];
}

function fmtAxis(iso, rng) {
  var d = new Date(iso);
  if (isNaN(d.getTime())) { return ""; }
  var p = function (n) { return (n < 10 ? "0" : "") + n; };
  if (rng === "30d") { return p(d.getUTCMonth() + 1) + "-" + p(d.getUTCDate()); }
  return p(d.getUTCHours()) + ":" + p(d.getUTCMinutes());
}

function legendItem(color, text, dashed) {
  var wrap = document.createElement("span");
  wrap.className = "item";
  var sw = document.createElement("span");
  sw.className = "swatch" + (dashed ? " dashed" : "");
  sw.style.color = color;
  var lbl = document.createElement("span");
  lbl.textContent = text;
  wrap.appendChild(sw);
  wrap.appendChild(lbl);
  return wrap;
}

function renderThroughputLegend(series) {
  var el = $("throughput-legend");
  if (!el) { return; }
  clear(el);
  series.forEach(function (s, i) {
    var color = SERIES_COLORS[i % SERIES_COLORS.length];
    el.appendChild(legendItem(color, s.label + " \u2193 rx", false));
    el.appendChild(legendItem(color, s.label + " \u2191 tx", true));
  });
}

function renderThroughputChart() {
  var container = $("throughput-chart");
  if (!container) { return; }
  clear(container);
  var series = (lastThroughput && lastThroughput.series) || [];
  renderThroughputLegend(series);

  var hasPoints = series.some(function (s) { return (s.points || []).length > 0; });
  if (!hasPoints) {
    var note = document.createElement("div");
    note.className = "empty";
    note.textContent = (lastThroughput === null)
      ? "loading\u2026"
      : "collecting samples \u2014 the first rate appears after the second poll";
    container.appendChild(note);
    return;
  }

  var W = Math.max(320, container.clientWidth || 600), H = 220;
  var padL = 70, padR = 14, padT = 10, padB = 24;
  var plotW = W - padL - padR, plotH = H - padT - padB;

  var tMin = Infinity, tMax = -Infinity, vMax = 0;
  series.forEach(function (s) {
    (s.points || []).forEach(function (p) {
      var t = Date.parse(p.t);
      if (!isNaN(t)) { if (t < tMin) { tMin = t; } if (t > tMax) { tMax = t; } }
      vMax = Math.max(vMax, p.rxBps || 0, p.txBps || 0);
    });
  });
  if (!isFinite(tMin) || !isFinite(tMax)) { return; }
  if (tMax <= tMin) { tMax = tMin + 60000; }
  if (vMax <= 0) { vMax = 1; }

  var x = function (t) { return padL + ((t - tMin) / (tMax - tMin)) * plotW; };
  var y = function (v) { return padT + plotH - (Math.max(0, v) / vMax) * plotH; };

  var svg = svgEl("svg", { viewBox: "0 0 " + W + " " + H, preserveAspectRatio: "none" });

  [0, 0.5, 1].forEach(function (f) {
    var gy = padT + plotH - f * plotH;
    svg.appendChild(svgEl("line", { class: "grid", x1: padL, y1: gy, x2: W - padR, y2: gy }));
    var lbl = svgEl("text", { x: padL - 6, y: gy + 3, "text-anchor": "end" });
    lbl.textContent = fmtRate(f * vMax);
    svg.appendChild(lbl);
  });
  svg.appendChild(svgEl("line", { class: "axis", x1: padL, y1: padT + plotH, x2: W - padR, y2: padT + plotH }));

  [[tMin, 0], [(tMin + tMax) / 2, 1], [tMax, 2]].forEach(function (pair) {
    var tx = pair[1] === 0 ? padL : (pair[1] === 2 ? W - padR : padL + plotW / 2);
    var anchor = pair[1] === 0 ? "start" : (pair[1] === 2 ? "end" : "middle");
    var lbl = svgEl("text", { x: tx, y: H - 8, "text-anchor": anchor });
    lbl.textContent = fmtAxis(new Date(pair[0]).toISOString(), throughputRange);
    svg.appendChild(lbl);
  });

  series.forEach(function (s, i) {
    var color = SERIES_COLORS[i % SERIES_COLORS.length];
    var pts = (s.points || []).slice().sort(function (a, b) { return Date.parse(a.t) - Date.parse(b.t); });
    if (!pts.length) { return; }
    var rx = pts.map(function (p) { return x(Date.parse(p.t)) + "," + y(p.rxBps || 0); }).join(" ");
    var tx = pts.map(function (p) { return x(Date.parse(p.t)) + "," + y(p.txBps || 0); }).join(" ");
    svg.appendChild(svgEl("polyline", { points: rx, fill: "none", stroke: color, "stroke-width": 1.8 }));
    svg.appendChild(svgEl("polyline", { points: tx, fill: "none", stroke: color, "stroke-width": 1.5, "stroke-dasharray": "5 3", opacity: 0.85 }));
  });

  container.appendChild(svg);
}

function fetchThroughput() {
  fetch("/api/throughput?range=" + encodeURIComponent(throughputRange),
    { headers: { "Accept": "application/json" }, cache: "no-store" })
    .then(function (res) {
      if (!res.ok) { throw new Error("HTTP " + res.status); }
      return res.json();
    })
    .then(function (data) { lastThroughput = data; renderThroughputChart(); })
    .catch(function () { /* keep the last chart; the status line reports failures */ });
}

function wireRangeSelector() {
  var el = $("throughput-range");
  if (!el) { return; }
  el.addEventListener("click", function (ev) {
    var btn = ev.target.closest ? ev.target.closest("button[data-range]") : null;
    if (!btn) { return; }
    var r = btn.getAttribute("data-range");
    if (r === throughputRange) { return; }
    throughputRange = r;
    el.querySelectorAll("button").forEach(function (b) { b.classList.toggle("active", b === btn); });
    fetchThroughput();
  });
}

/* ------------------------------------------------------------------ */
/* Latency panel                                                       */
/* ------------------------------------------------------------------ */

function sparkline(history) {
  var W = 130, H = 22, pad = 3;
  var svg = svgEl("svg", { class: "spark", width: W, height: H, viewBox: "0 0 " + W + " " + H });
  var pts = (history || []).filter(function (p) { return typeof p.rttMsAvg === "number"; });
  if (pts.length < 2) {
    var t = svgEl("text", { x: pad, y: H - 7 });
    t.textContent = pts.length ? "\u2013" : "no data";
    svg.appendChild(t);
    return svg;
  }
  var vMax = 0;
  pts.forEach(function (p) { vMax = Math.max(vMax, p.rttMsAvg); });
  if (vMax <= 0) { vMax = 1; }
  var step = (W - 2 * pad) / (pts.length - 1);
  var d = pts.map(function (p, i) {
    var xx = pad + i * step;
    var yy = H - pad - (p.rttMsAvg / vMax) * (H - 2 * pad);
    return xx + "," + yy;
  }).join(" ");
  svg.appendChild(svgEl("polyline", { points: d, fill: "none", stroke: "#58a6ff", "stroke-width": 1.4 }));
  return svg;
}

function renderLatency(data) {
  var tbody = $("latency-table").querySelector("tbody");
  clear(tbody);
  var rows = data.latency || [];
  if (rows.length === 0) {
    tbody.appendChild(row([colspanCell("no uplinks configured", 5)]));
    return;
  }
  rows.forEach(function (l) {
    var rtt = td(l.rttMsAvg ? l.rttMsAvg.toFixed(2) + " ms" : "\u2013", "num");
    var loss = td((l.lossPct || 0).toFixed(0) + " %", "num");
    if (l.lossPct >= 50) { loss.style.color = "var(--bad)"; }
    else if (l.lossPct > 0) { loss.style.color = "var(--warn)"; }
    var spark = document.createElement("td");
    spark.appendChild(sparkline(l.history || []));
    tbody.appendChild(row([
      td(l.label, "mono"),
      td(l.target, "mono"),
      rtt,
      loss,
      spark
    ]));
  });
}

/* ------------------------------------------------------------------ */
/* Tunnels panel                                                       */
/* ------------------------------------------------------------------ */

/* fmtShortDuration renders a duration as one coarse unit ("45s", "2m", "3h",
   "1d") for the compact peer table. */
function fmtShortDuration(seconds) {
  if (!seconds || seconds < 0) { return "0s"; }
  var d = Math.floor(seconds / 86400);
  var h = Math.floor((seconds % 86400) / 3600);
  var m = Math.floor((seconds % 3600) / 60);
  if (d > 0) { return d + "d"; }
  if (h > 0) { return h + "h"; }
  if (m > 0) { return m + "m"; }
  return (seconds % 60) + "s";
}

/* peerHandshake renders the handshake of one peer: "up 2m" while the tunnel is
   considered up, "<age> ago" once the handshake went stale, "never" for a peer
   that has not connected yet. */
function peerHandshake(p) {
  if (!p.handshakeKnown) { return { text: "never", up: false }; }
  var s = p.handshakeSeconds || 0;
  if (p.up) { return { text: "up " + fmtShortDuration(s), up: true }; }
  return { text: fmtShortDuration(s) + " ago", up: false };
}

/* peerRow renders the peer list of one tunnel as a nested compact table inside
   a full-width row, directly below the tunnel itself. */
function peerRow(t) {
  var peers = t.peers || [];
  if (peers.length === 0) { return null; }

  var cell = document.createElement("td");
  cell.colSpan = 6;
  var table = document.createElement("table");
  table.className = "table compact peers";

  var thead = document.createElement("thead");
  thead.appendChild(row([
    th("Peer"), th("Endpoint"), th("Allowed IPs"), th("Handshake"),
    th("RX"), th("TX")
  ]));
  table.appendChild(thead);

  var tbody = document.createElement("tbody");
  peers.forEach(function (p) {
    var hs = peerHandshake(p);
    var hsCell = document.createElement("td");
    var pill = document.createElement("span");
    pill.className = "pill " + (hs.up ? "up" : "down");
    pill.textContent = hs.text;
    hsCell.appendChild(pill);
    tbody.appendChild(row([
      td(p.name, "mono"),
      td(p.endpoint || "\u2013", "mono"),
      td(p.allowedIPs || "\u2013", "mono"),
      hsCell,
      td(fmtBytes(p.rxBytes, true), "num"),
      td(fmtBytes(p.txBytes, true), "num")
    ]));
  });
  table.appendChild(tbody);

  cell.appendChild(table);
  var tr = document.createElement("tr");
  tr.className = "peer-row";
  tr.appendChild(cell);
  return tr;
}

function renderTunnels(data) {
  var tbody = $("tunnels-table").querySelector("tbody");
  clear(tbody);
  var rows = data.tunnels || [];
  if (rows.length === 0) {
    tbody.appendChild(row([colspanCell("no wireguard tunnels detected", 6)]));
    return;
  }
  rows.forEach(function (t) {
    var stateCell = document.createElement("td");
    var pill = document.createElement("span");
    pill.className = "pill " + (t.up ? "up" : "down");
    pill.textContent = t.state || (t.up ? "u/u" : "down");
    stateCell.appendChild(pill);
    tbody.appendChild(row([
      td(t.name, "mono"),
      stateCell,
      td(t.peerCount, "num"),
      td(fmtRate(t.rxBps), "num"),
      td(fmtRate(t.txBps), "num"),
      td(t.description || "")
    ]));
    var peers = peerRow(t);
    if (peers) { tbody.appendChild(peers); }
  });
}

/* ------------------------------------------------------------------ */
/* Sortable connected-clients table                                    */
/* ------------------------------------------------------------------ */

function ipToNumber(ip) {
  var p = String(ip || "").split(".");
  if (p.length !== 4) { return NaN; }
  var n = 0;
  for (var i = 0; i < 4; i++) {
    var o = parseInt(p[i], 10);
    if (isNaN(o) || o < 0 || o > 255) { return NaN; }
    n = n * 256 + o;
  }
  return n;
}

function leaseTime(c) {
  if (!c.leaseExpiry) { return Infinity; }
  var t = Date.parse(String(c.leaseExpiry).replace(/\//g, "-").replace(" ", "T"));
  return isNaN(t) ? Infinity : t;
}

var CLIENT_COMPARATORS = {
  ip: function (c) { var v = ipToNumber(c.ip); return isNaN(v) ? -1 : v; },
  hostname: function (c) { return (c.hostname || "").toLowerCase(); },
  mac: function (c) { return c.mac || ""; },
  lease: function (c) { return leaseTime(c); },
  flows: function (c) { return c.flows || 0; },
  orig: function (c) { return c.origBytes || 0; },
  reply: function (c) { return c.replyBytes || 0; },
  total: function (c) { return clientTotal(c); }
};

function sortClients(clients, st) {
  var get = CLIENT_COMPARATORS[st.key];
  if (!get) { return clients; }
  var arr = clients.slice();
  arr.sort(function (a, b) {
    var va = get(a), vb = get(b), r;
    if (typeof va === "number" && typeof vb === "number") {
      r = va - vb;
      if (isNaN(r)) { r = 0; }
    } else {
      r = String(va).localeCompare(String(vb));
    }
    if (r === 0) { r = (ipToNumber(a.ip) || 0) - (ipToNumber(b.ip) || 0); }
    return st.dir * r;
  });
  return arr;
}

function updateSortIndicators() {
  var table = $("clients-table");
  table.querySelectorAll("th[data-sort]").forEach(function (th) {
    th.classList.remove("sorted-asc", "sorted-desc");
  });
  if (!clientSort.key) { return; }
  var active = table.querySelector('th[data-sort="' + clientSort.key + '"]');
  if (active) { active.classList.add(clientSort.dir > 0 ? "sorted-asc" : "sorted-desc"); }
}

function wireClientSort() {
  var table = $("clients-table");
  table.querySelectorAll("th[data-sort]").forEach(function (th) {
    th.classList.add("sortable");
    th.addEventListener("click", function () {
      var key = th.getAttribute("data-sort");
      if (clientSort.key === key) { clientSort.dir = -clientSort.dir; }
      else { clientSort.key = key; clientSort.dir = 1; }
      if (lastData) { renderClients(lastData); }
    });
  });
}

window.addEventListener("resize", function () { renderThroughputChart(); });

wireClientSort();
wireRangeSelector();
fetchStatus();
