// Bedrock fleet: charts (Apache ECharts), the theme and sidebar toggles, and table search, sort and pages.
// Every chart draws data the page already shows in a table; without JS the table is shown.
(function () {
  "use strict";
  var root = document.documentElement;

  function css(name) { return getComputedStyle(root).getPropertyValue(name).trim(); }
  function palette() { return ["--c0", "--c2", "--c7", "--c3", "--c4", "--c5", "--c6", "--c1"].map(css); }
  function usd(v, d) {
    if (v == null) return "—";
    return "$" + Number(v).toLocaleString("en-US", { minimumFractionDigits: d || 0, maximumFractionDigits: d || 0 });
  }
  function short(m) {
    var p = m.split("-"), t = new Date(Date.UTC(+p[0], +p[1] - 1, 1));
    return t.toLocaleString("en-US", { month: "short", timeZone: "UTC" }) + (p[2] ? " " + +p[2] : " " + p[0]);
  }
  function range(n) { var a = []; for (var i = 1; i <= n; i++) a.push(i); return a; }
  function daysIn(m) { var p = m.split("-"); return new Date(Date.UTC(+p[0], +p[1], 0)).getUTCDate(); }

  function base() {
    var text = css("--muted"), line = css("--line");
    return {
      animationDuration: 250, color: palette(),
      textStyle: { fontFamily: getComputedStyle(document.body).fontFamily, color: text },
      grid: { left: 8, right: 16, top: 16, bottom: 28, containLabel: true },
      tooltip: { trigger: "axis", backgroundColor: css("--text"), borderWidth: 0, textStyle: { color: css("--panel"), fontSize: 12 } },
      legend: { bottom: 0, icon: "roundRect", itemWidth: 12, itemHeight: 3, textStyle: { color: text } },
      xAxis: { axisLine: { lineStyle: { color: line } }, axisTick: { show: false }, axisLabel: { color: text } },
      yAxis: { splitLine: { lineStyle: { color: css("--line2") } }, axisLabel: { color: text } },
    };
  }
  function merge(a, b) {
    for (var k in b) {
      if (b[k] && typeof b[k] === "object" && !Array.isArray(b[k]) && a[k] && typeof a[k] === "object") merge(a[k], b[k]);
      else a[k] = b[k];
    }
    return a;
  }
  function money(axis) { axis.axisLabel = merge(axis.axisLabel || {}, { formatter: function (v) { return v >= 1000 ? "$" + (v / 1000) + "k" : "$" + v; } }); return axis; }

  // Spend by day of month: the month, its forecast, and the compare months.
  function spend(d, st) {
    var cum = st.mode !== "daily", c = palette(), n = 0;
    d.series.forEach(function (s) { n = Math.max(n, daysIn(s.month)); });
    var series = d.series.map(function (s, i) {
      return {
        name: s.name, type: cum ? "line" : (i === 0 ? "bar" : "line"), data: cum ? s.cumulative : s.daily, showSymbol: false,
        smooth: false, z: i === 0 ? 3 : 2, barMaxWidth: 14,
        lineStyle: { width: i === 0 ? 3 : 2, type: i > 1 ? "dotted" : "solid", color: i === 0 ? c[0] : c[Math.min(i, 2)] },
        itemStyle: { color: i === 0 ? (cum ? c[0] : css("--brand2")) : c[Math.min(i, 2)], borderRadius: [3, 3, 0, 0] },
        areaStyle: i === 0 && cum ? { color: css("--brand2") + "22" } : undefined,
      };
    });
    var f = d.forecast;
    if (f) {
      var fd = new Array(f.to_day).fill(null);
      if (cum) {
        for (var i = f.from_day; i <= f.to_day; i++) fd[i - 1] = +(f.from + (f.to - f.from) * (i - f.from_day) / Math.max(1, f.to_day - f.from_day)).toFixed(2);
      } else {
        for (var j = f.from_day + 1; j <= f.to_day; j++) fd[j - 1] = f.daily;
      }
      series.push({
        name: "Forecast", type: cum ? "line" : "bar", data: fd, showSymbol: false, barMaxWidth: 14, stack: cum ? undefined : null,
        lineStyle: { type: "dashed", width: 2, color: c[0] }, itemStyle: { color: "transparent", borderColor: c[0], borderType: "dashed", borderWidth: 1 },
        // A mark on the last point, not endLabel: the series starts with nulls, which put endLabel at NaN.
        markPoint: cum ? { symbol: "circle", symbolSize: 6, itemStyle: { color: c[0] }, silent: true, animation: false,
          data: [{ coord: [f.to_day - 1, fd[f.to_day - 1]] }],
          label: { show: true, position: "top", align: "right", offset: [0, -2], color: c[0], fontWeight: 600,
            formatter: function () { return "forecast " + usd(f.to); } } } : undefined,
      });
    }
    return merge(base(), {
      xAxis: { type: "category", data: range(n), boundaryGap: !cum },
      yAxis: money({ type: "value" }),
      tooltip: { valueFormatter: function (v) { return usd(v, 2); } },
      series: series,
    });
  }

  // Monthly trend, with the current month's forecast remainder stacked on top.
  function trend(d) {
    var c = palette(), last = d.trend.length - 1;
    var actual = d.trend.map(function (m, i) {
      return { value: m.tracked_usd, itemStyle: { color: i === last ? c[0] : css("--brand2") + (i >= last - 1 ? "" : "99") } };
    });
    var rest = d.trend.map(function (m, i) {
      return i === last && d.trend_forecast != null ? Math.max(0, +(d.trend_forecast - m.tracked_usd).toFixed(2)) : null;
    });
    return merge(base(), {
      legend: { show: false },
      // Month names alone, or with the year's last two digits when the bars span more than a year.
      xAxis: { type: "category", data: d.trend.map(function (m) { var s = short(m.month).split(" "); return d.trend.length > 12 ? s[0] + " " + s[1].slice(2) : s[0]; }) },
      yAxis: money({ type: "value" }),
      tooltip: { valueFormatter: function (v) { return usd(v); } },
      series: [
        { name: "Spend", type: "bar", stack: "m", data: actual, barMaxWidth: 26, itemStyle: { borderRadius: [4, 4, 0, 0] } },
        { name: "Forecast remainder", type: "bar", stack: "m", data: rest, barMaxWidth: 26,
          itemStyle: { color: "transparent", borderColor: c[0], borderType: "dashed", borderWidth: 1.5, borderRadius: [4, 4, 0, 0] } },
      ],
    });
  }

  // Models over time: rank (a bump chart), share or spend.
  function rank(d, st) {
    var r = st.period === "daily" ? d.daily : d.monthly, metric = st.metric || "rank";
    var models = (r.models || []).slice(0, 8);
    var labels = r.periods.map(function (p) { return st.period === "daily" ? +p.slice(8) : short(p).split(" ")[0]; });
    var max = 1;
    var series = models.map(function (m) {
      return {
        name: m.model, type: "line", smooth: metric === "rank" ? 0.3 : false, symbolSize: 7, connectNulls: false,
        stack: metric === "share" ? "s" : undefined, areaStyle: metric === "share" ? { opacity: 0.35 } : undefined,
        endLabel: metric === "rank" ? { show: true, formatter: "{a}", fontSize: 11, color: css("--text"), textBorderWidth: 0 } : undefined,
        data: m.periods.map(function (p) {
          if (!p.rank) return null;
          max = Math.max(max, p.rank);
          return { value: metric === "rank" ? p.rank : metric === "share" ? p.share_percent : p.tracked_usd, p: p };
        }),
      };
    });
    var opt = merge(base(), {
      grid: { right: metric === "rank" ? 110 : 16, top: 20, bottom: metric === "rank" ? 24 : 48 },
      legend: { show: metric !== "rank", type: "scroll" },
      xAxis: { type: "category", data: labels, boundaryGap: false, offset: metric === "rank" ? 14 : 0 },
      yAxis: metric === "rank"
        ? { type: "value", inverse: true, min: 1, max: max, interval: 1, axisLabel: { formatter: "#{value}" } }
        : metric === "share" ? { type: "value", max: 100, axisLabel: { formatter: "{value}%" } } : money({ type: "value" }),
      tooltip: {
        formatter: function (ps) {
          var out = "<b>" + (ps[0] ? ps[0].axisValueLabel : "") + "</b>";
          ps.filter(function (x) { return x.data; }).sort(function (a, b) { return a.data.p.rank - b.data.p.rank; }).forEach(function (x) {
            var p = x.data.p;
            out += "<br>" + x.marker + "#" + p.rank + " " + x.seriesName + " · " + usd(p.tracked_usd) + " · " + p.share_percent + "% · " + p.active_users + " users";
          });
          return out;
        },
      },
      series: series,
    });
    return opt;
  }

  // A setup's days: bars of the month, a line of the compare month, outlined forecast days.
  function daily(d, st) {
    d.trend = null;
    return spend(d, { mode: st.mode === "cumulative" ? "cumulative" : "daily" });
  }

  var builders = { spend: spend, trend: trend, rank: rank, daily: daily };
  var charts = [];

  function setup(card) {
    var src = document.getElementById(card.getAttribute("data-src"));
    if (!src || !window.echarts) return;
    var data = JSON.parse(src.textContent), kind = card.getAttribute("data-chart"), st = {};
    var empty = kind === "trend" ? !(data.trend || []).some(function (m) { return m.tracked_usd > 0; })
      : kind === "rank" ? !(data.monthly.models || []).length
      : !data.series.some(function (s) { return (s.daily || []).length; });
    if (empty) return;
    card.querySelectorAll(".seg button[aria-pressed=true]").forEach(function (b) { st[b.parentNode.getAttributeNames().filter(function (a) { return a.indexOf("data-") === 0; })[0].slice(5)] = b.getAttribute("data-v"); });
    var plot = card.querySelector(".plot");
    card.classList.add("drawn");
    var chart = echarts.init(plot, null, { renderer: "svg" });
    function draw() { chart.setOption(builders[kind](data, st), true); }
    draw();
    charts.push({ chart: chart, draw: draw });
    card.querySelectorAll(".seg").forEach(function (seg) {
      var key = seg.getAttributeNames().filter(function (a) { return a.indexOf("data-") === 0; })[0].slice(5);
      seg.addEventListener("click", function (e) {
        var b = e.target.closest("button");
        if (!b) return;
        seg.querySelectorAll("button").forEach(function (x) { x.setAttribute("aria-pressed", x === b ? "true" : "false"); });
        st[key] = b.getAttribute("data-v");
        if (key === "view") {
          card.classList.toggle("as-table", st.view === "table");
          if (st.view === "chart") chart.resize();
        } else draw();
        // The rank chart's table follows its period and metric.
        card.querySelectorAll("table[data-for]").forEach(function (t) {
          t.hidden = t.getAttribute("data-for") !== (st.period || "monthly") + "-" + (st.metric || "rank");
        });
      });
    });
  }

  // Tables: search (data-search names the table), sort by header, pages of data-page rows.
  function table(t) {
    var body = t.tBodies[0], size = +t.getAttribute("data-page") || 0, page = 0, q = "";
    var rows = Array.prototype.slice.call(body.rows).filter(function (r) { return !r.querySelector(".empty"); });
    if (!rows.length) return;
    var pager = null;
    if (size && rows.length > size) {
      pager = document.createElement("div");
      pager.className = "pager";
      t.closest(".scroll").after(pager);
    }
    function show() {
      var hits = rows.filter(function (r) { return !q || r.textContent.toLowerCase().indexOf(q) >= 0; });
      var pages = size ? Math.max(1, Math.ceil(hits.length / size)) : 1;
      page = Math.min(page, pages - 1);
      rows.forEach(function (r) { r.hidden = true; });
      hits.forEach(function (r, i) { r.hidden = size ? Math.floor(i / size) !== page : false; });
      if (!pager) return;
      pager.textContent = "";
      var info = document.createElement("span");
      info.textContent = hits.length ? "Showing " + (page * size + 1) + "–" + Math.min(hits.length, (page + 1) * size) + " of " + hits.length : "No matches";
      var prev = document.createElement("button"), next = document.createElement("button");
      prev.type = next.type = "button";
      prev.textContent = "‹ Previous"; next.textContent = "Next ›";
      prev.disabled = page === 0; next.disabled = page >= pages - 1;
      prev.onclick = function () { page--; show(); };
      next.onclick = function () { page++; show(); };
      pager.append(info, prev, next);
    }
    var input = document.querySelector('[data-search="' + t.id + '"]');
    if (input) input.addEventListener("input", function () { q = input.value.trim().toLowerCase(); page = 0; show(); });
    t.querySelectorAll("th.sortable").forEach(function (th, col) {
      th.tabIndex = 0;
      function sort() {
        var cur = th.getAttribute("aria-sort"), dir;
        if (cur) dir = cur === "descending" ? "ascending" : "descending";
        else {
          // First click: numbers largest first, text A to Z, as on the server-sorted pages.
          var first = rows.map(key).filter(function (v) { return v !== "" && v !== "—" && v !== "-"; })[0];
          dir = typeof first === "number" ? "descending" : "ascending";
        }
        t.querySelectorAll("th").forEach(function (x) { x.removeAttribute("aria-sort"); });
        th.setAttribute("aria-sort", dir);
        function key(r) {
          var c = r.cells[th.cellIndex];
          if (!c) return "";
          var v = c.getAttribute("data-v");
          if (v === null) v = c.textContent.trim().replace(/[$,%▲▼#]/g, "");
          var n = parseFloat(v);
          return v !== "" && !isNaN(n) && /^-?[\d.]+/.test(v) ? n : v.toLowerCase();
        }
        rows.sort(function (a, b) {
          var x = key(a), y = key(b), r;
          var xm = x === "" || x === "—" || x === "-", ym = y === "" || y === "—" || y === "-";
          if (xm || ym) r = (xm ? 1 : 0) - (ym ? 1 : 0);
          else r = (x < y ? -1 : x > y ? 1 : 0) * (dir === "ascending" ? 1 : -1);
          return r;
        });
        rows.forEach(function (r) { body.appendChild(r); });
        page = 0; show();
      }
      // The column's info button explains it; it doesn't sort.
      th.addEventListener("click", function (e) { if (!e.target.closest(".tip")) sort(); });
      th.addEventListener("keydown", function (e) { if (!e.target.closest(".tip") && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); sort(); } });
    });
    show();
  }

  // The theme picker in the account menu: light, dark, or the system's (no saved choice).
  function theme() {
    var box = document.getElementById("theme");
    if (!box) return;
    box.hidden = false;
    var picks = box.querySelectorAll("[data-theme-pick]");
    function mark() {
      var cur = root.getAttribute("data-theme") || "system";
      picks.forEach(function (b) { b.setAttribute("aria-pressed", String(b.getAttribute("data-theme-pick") === cur)); });
    }
    picks.forEach(function (b) {
      b.addEventListener("click", function () {
        var t = b.getAttribute("data-theme-pick");
        try {
          if (t === "system") localStorage.removeItem("theme"); else localStorage.setItem("theme", t);
        } catch (e) {}
        if (t === "system") root.removeAttribute("data-theme"); else root.setAttribute("data-theme", t);
        mark();
        charts.forEach(function (c) { c.draw(); });
      });
    });
    mark();
  }

  // The account menu (a details element): aria-expanded on its summary, Esc and a click outside close it.
  function menu() {
    var d = document.getElementById("acct-menu");
    if (!d) return;
    var sum = d.querySelector("summary");
    function sync() { sum.setAttribute("aria-expanded", String(d.open)); }
    d.addEventListener("toggle", sync);
    // The toggle event comes a task later; the click (or Enter/Space) flips the state right away.
    sum.addEventListener("click", function () { sum.setAttribute("aria-expanded", String(!d.open)); });
    sync();
    document.addEventListener("keydown", function (e) {
      if (e.key === "Escape" && d.open) { d.open = false; sync(); sum.focus(); }
    });
    document.addEventListener("click", function (e) { if (d.open && !d.contains(e.target)) { d.open = false; sync(); } });
  }

  // The sidebar toggle: the rail shows icons only; the choice is kept like the theme.
  function rail() {
    var b = document.getElementById("rail");
    if (!b) return;
    var label = b.querySelector(".sr-only");
    function sync() {
      var on = root.classList.contains("rail");
      var text = on ? "Expand the sidebar" : "Collapse the sidebar";
      b.setAttribute("aria-expanded", on ? "false" : "true");
      b.title = text; label.textContent = text;
    }
    b.hidden = false;
    sync();
    b.addEventListener("click", function () {
      var on = root.classList.toggle("rail");
      try { localStorage.setItem("sidebar", on ? "rail" : "full"); } catch (e) {}
      sync();
      charts.forEach(function (c) { c.chart.resize(); });
    });
  }

  // Column help: place the tooltip by its button, in the window, outside the table's scroll box.
  function tip(e) {
    var b = e.target.closest && e.target.closest(".tip");
    if (!b) return;
    var t = document.getElementById(b.getAttribute("aria-describedby"));
    if (!t) return;
    t.classList.add("placed");
    var r = b.getBoundingClientRect(), w = t.offsetWidth, h = t.offsetHeight;
    var x = Math.max(8, Math.min(r.left - 12, innerWidth - w - 8));
    var y = r.bottom + 6 + h > innerHeight - 8 ? r.top - 6 - h : r.bottom + 6;
    t.style.left = x + "px"; t.style.top = Math.max(8, y) + "px";
  }

  document.addEventListener("DOMContentLoaded", function () {
    document.addEventListener("mouseover", tip);
    document.addEventListener("focusin", tip);
    menu();
    theme();
    rail();
    // The ID list follows the account: IDs of other accounts are hidden, and a chosen ID that
    // the new account lacks goes back to All, before the filters submit (registered first).
    // Without JavaScript, Show does it on the server.
    document.querySelectorAll("form.filters select[name=account]").forEach(function (acc) {
      var ids = acc.form.querySelector("select[name=id]");
      if (!ids) return;
      acc.addEventListener("change", function () {
        ids.querySelectorAll("option[data-accounts]").forEach(function (o) {
          var off = acc.value !== "" && o.dataset.accounts.split(" ").indexOf(acc.value) < 0;
          o.hidden = o.disabled = off;
          if (off && o.selected) ids.value = "";
        });
      });
    });
    // Filters apply as soon as they change: selects and checkboxes at once, text boxes when they
    // lose focus or on Enter (a change event), not per keystroke. The page comes back with the
    // same control focused and at the same scroll position.
    var back = null;
    try { back = JSON.parse(sessionStorage.getItem("refilter") || "null"); sessionStorage.removeItem("refilter"); } catch (e) {}
    document.querySelectorAll("form[data-autosubmit]").forEach(function (f) {
      f.querySelectorAll("select, input:not([type=hidden])").forEach(function (c) {
        c.addEventListener("change", function () {
          try { sessionStorage.setItem("refilter", JSON.stringify({ path: location.pathname, name: c.name, y: window.scrollY })); } catch (e) {}
          f.requestSubmit ? f.requestSubmit() : f.submit();
        });
        if (back && back.path === location.pathname && c.name === back.name) {
          c.focus({ preventScroll: true });
          window.scrollTo(0, back.y);
        }
      });
    });
    document.querySelectorAll("[data-chart]").forEach(setup);
    document.querySelectorAll("table[data-table]").forEach(table);
    var t;
    window.addEventListener("resize", function () {
      clearTimeout(t);
      t = setTimeout(function () { charts.forEach(function (c) { c.chart.resize(); }); }, 150);
    });
  });
})();
