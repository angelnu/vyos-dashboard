/* VyOS dashboard frontend: fetches /api/status and renders it.
   All values are written with textContent - the router data is untrusted. */
"use strict";

var refreshTimer = null;
var nextRefresh = 0;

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
  var clients = data.clients || [];
  $("clients-hint").textContent = accounted
    ? clients.length + " client(s), traffic from conntrack accounting"
    : clients.length + " client(s), byte counters are disabled on the router (nf_conntrack_acct=0) - flows are shown instead";

  if (clients.length === 0) {
    tbody.appendChild(row([colspanCell("no clients reported", 8)]));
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
      td(protos, "lo")
    ]));
  });
}

function render(data) {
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
  renderRouters(data);
  renderClients(data);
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

fetchStatus();
