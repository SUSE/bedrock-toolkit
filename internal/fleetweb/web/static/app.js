// Bedrock fleet: charts (Apache ECharts), the theme and sidebar toggles, and table search, sort and pages.
// Every chart draws data the page already shows in a table; without JS the table is shown.
(function () {
  "use strict";
  var root = document.documentElement;

  function css(name) { return getComputedStyle(root).getPropertyValue(name).trim(); }
  // withFilters adds the page's carried shared filters (month.go) supported by the target path,
  // without overwriting any parameter href already sets.
  function pageFilterKeys(path) {
    if (!path || path === "/") return ["month", "compare", "group", "account", "id", "product", "call_region"];
    if (path === "/setups") return ["month", "group", "account", "id"];
    if (path === "/users") return ["month", "group", "account", "id", "product"];
    if (path === "/products" || path === "/spend" || path === "/days" || path === "/months") return ["month", "group", "account", "id", "product", "call_region"];
    if (path === "/regions" || path === "/models") return ["month", "group", "account", "id", "product"];
    if (path.indexOf("/setups/") === 0) return ["month", "compare"];
    if (path === "/groups") return [];
    return ["month"];
  }
  function withFilters(href) {
    if (!href || href.charAt(0) !== "/" || href.charAt(1) === "/") return href;
    var fmeta = document.querySelector('meta[name="fleet-filters"]');
    var mmeta = document.querySelector('meta[name="fleet-month"]');
    var carried = fmeta ? new URLSearchParams(fmeta.content) : (mmeta ? new URLSearchParams({ month: mmeta.content }) : null);
    if (!carried) return href;
    var u = new URL(href, location.origin);
    pageFilterKeys(u.pathname).forEach(function (k) {
      var v = carried.get(k);
      if (v && !u.searchParams.has(k)) u.searchParams.set(k, v);
    });
    return u.pathname + u.search + u.hash;
  }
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

  // How many bars apart axis labels must be so they don't touch: the widest label (measured in CSS
  // pixels, so the same at any device pixel ratio) plus a gap, over each bar's share of the plot,
  // less the y-axis labels and grid padding. It reads the plot's width now, so it follows resizes.
  var meter;
  function labelStep(plot, labels, size) {
    meter = meter || document.createElement("canvas").getContext("2d");
    meter.font = size + "px " + getComputedStyle(document.body).fontFamily;
    var widest = 0;
    labels.forEach(function (l) { widest = Math.max(widest, meter.measureText(l).width); });
    var slot = Math.max(1, plot.clientWidth - 72) / Math.max(1, labels.length);
    return Math.max(1, Math.ceil((widest + 10) / slot));
  }

  function base() {
    var text = css("--muted"), line = css("--line");
    return {
      animationDuration: 250, color: palette(),
      textStyle: { fontFamily: getComputedStyle(document.body).fontFamily, color: text },
      grid: { left: 8, right: 16, top: 16, bottom: 28, containLabel: true },
      tooltip: { trigger: "axis", className: "ctip", backgroundColor: css("--panel"), borderColor: css("--line"), borderWidth: 1, padding: [8, 10],
        textStyle: { color: css("--text"), fontSize: 12 }, extraCssText: "border-radius:8px;box-shadow:0 8px 24px rgba(0,0,0,.24)",
        axisPointer: { lineStyle: { color: css("--faint") } } },
      legend: { bottom: 0, icon: "roundRect", itemWidth: 12, itemHeight: 3, textStyle: { color: text } },
      xAxis: { axisLine: { lineStyle: { color: line } }, axisTick: { show: false }, axisLabel: { color: text } },
      yAxis: { splitLine: { lineStyle: { color: css("--line2") } }, axisLabel: { color: text } },
    };
  }
  function esc(t) { return String(t).replace(/[&<>"]/g, function (c) { return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]; }); }
  // A tooltip: a title, then a row per series with its colour, name and value (and a note).
  function tipHTML(title, rows) {
    return '<div class="ctip-h">' + esc(title) + "</div>" + rows.map(function (r) {
      return '<div class="ctip-r"><i style="background:' + esc(r.color) + '"></i><span>' + esc(r.label) + "</span><b>" + esc(r.value) + "</b>" +
        (r.note ? '<small>' + esc(r.note) + "</small>" : "") + "</div>";
    }).join("");
  }
  function color(p) { return typeof p.color === "string" ? p.color : css("--c0"); }
  function rowsOf(ps, fmt) {
    return ps.filter(function (p) { var v = p.value && typeof p.value === "object" ? p.value.value : p.value; return v != null && v !== "-"; })
      .map(function (p) { var v = p.value && typeof p.value === "object" ? p.value.value : p.value; return { color: color(p), label: p.seriesName, value: fmt(v) }; });
  }
  function merge(a, b) {
    for (var k in b) {
      if (b[k] && typeof b[k] === "object" && !Array.isArray(b[k]) && a[k] && typeof a[k] === "object") merge(a[k], b[k]);
      else a[k] = b[k];
    }
    return a;
  }
  function money(axis) { axis.axisLabel = merge(axis.axisLabel || {}, { formatter: function (v) { return v >= 1000 ? "$" + (v / 1000) + "k" : "$" + v; } }); return axis; }

  // The largest value of the series, ignoring the gaps.
  function top(ss) {
    var m = 0;
    ss.forEach(function (x) { (x.data || []).forEach(function (v) { if (v != null && +v > m) m = +v; }); });
    return m;
  }

  // Spend by day of month: the month, its forecast, and the compare months.
  function spend(d, st) {
    var cum = st.mode !== "daily", c = palette(), n = 0;
    d.series.forEach(function (s) { n = Math.max(n, daysIn(s.month)); });
    var series = d.series.map(function (s, i) {
      var pts = (s.daily || []).length;
      return {
        name: s.name, type: cum ? "line" : (i === 0 ? "bar" : "line"), data: cum ? s.cumulative : s.daily, showSymbol: pts <= 1, symbolSize: 6,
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
    // My usage: the person's monthly limit, a reference for the running total, kept on the scale.
    var lim = cum && d.limit ? d.limit : null;
    if (lim) series[0].markLine = { silent: true, symbol: "none", animation: false, data: [{ yAxis: lim }],
      lineStyle: { color: css("--bad"), type: "solid", width: 1.5 },
      label: { position: "insideEndTop", color: css("--bad-ink"), fontWeight: 600, formatter: function () { return "limit " + usd(lim); } } };
    return merge(base(), {
      xAxis: { type: "category", data: range(n), boundaryGap: !cum },
      yAxis: money(lim && lim > top(series) ? { type: "value", max: lim } : { type: "value" }),
      tooltip: { formatter: function (ps) { return ps && ps.length ? tipHTML("Day " + ps[0].axisValue, rowsOf(ps, function (v) { return usd(v, 2); })) : ""; } },
      series: series,
    });
  }

  // Monthly trend, with the current month's forecast remainder stacked on top.
  function trend(d, st, plot) {
    var c = palette(), last = d.trend.length - 1;
    // The month the page shows is the bright bar, the one before it the next brightest.
    var sel = d.trend.map(function (m) { return m.month; }).indexOf(d.month);
    if (sel < 0) sel = last;
    var names = d.trend.map(function (m) { var s = short(m.month).split(" "); return d.trend.length > 12 ? s[0] + " " + s[1].slice(2) : s[0]; });
    // The current month is partial: without a forecast on top, its bar is outlined, not solid.
    var open = d.trend_forecast == null;
    var actual = d.trend.map(function (m, i) {
      var st = { color: i === sel ? c[0] : css("--brand2") + (i === sel - 1 ? "" : "99") };
      if (m.partial && open) st = { color: c[0] + "55", borderColor: c[0], borderType: "dashed", borderWidth: 1.5 };
      return { value: m.tracked_usd, itemStyle: st };
    });
    var rest = d.trend.map(function (m, i) {
      return i === last && d.trend_forecast != null ? Math.max(0, +(d.trend_forecast - m.tracked_usd).toFixed(2)) : null;
    });
    return merge(base(), {
      legend: { show: false },
      // Month names alone, or with the year's last two digits when the bars span more than a year.
      // Every step-th month is labelled, counted back from the month shown so the last bar always has its name.
      xAxis: { type: "category", axisLabel: { fontSize: 11, interval: function (i) { return (last - i) % labelStep(plot, names, 11) === 0; } },
        data: names },
      yAxis: money({ type: "value" }),
      tooltip: { formatter: function (ps) { if (!ps || !ps.length) return ""; var m = d.trend[ps[0].dataIndex]; return tipHTML(short(m.month) + (m.partial ? " (so far)" : ""), rowsOf(ps, function (v) { return usd(v); })); } },
      // A past month has no forecast: an all-empty stacked series lays its labels out at NaN.
      series: [
        { name: "Spend", type: "bar", stack: "m", data: actual, barMaxWidth: 26, itemStyle: { borderRadius: [4, 4, 0, 0] } },
      ].concat(rest.some(function (v) { return v != null; }) ? [
        { name: "Forecast remainder", type: "bar", stack: "m", data: rest, barMaxWidth: 26,
          itemStyle: { color: "transparent", borderColor: c[0], borderType: "dashed", borderWidth: 1.5, borderRadius: [4, 4, 0, 0] } },
      ] : []),
    });
  }

  // Models over time: rank (a bump chart), share or spend.
  function rank(d, st) {
    var r = st.period === "daily" ? d.daily : d.monthly, metric = st.metric || "rank";
    var models = (r && r.models || []).slice(0, 8);
    if (!models.length) {
      return {
        animation: false,
        title: {
          text: st.period === "daily" ? "No daily model usage in this month yet." : "No model usage in this period.",
          left: "center", top: "middle",
          textStyle: { color: css("--muted"), fontSize: 13, fontWeight: 400, fontFamily: getComputedStyle(document.body).fontFamily },
        },
        xAxis: { show: false }, yAxis: { show: false }, series: [],
      };
    }
    var labels = r.periods.map(function (p) { return st.period === "daily" ? +p.slice(8) : short(p).split(" ")[0]; });
    var max = 1;
    var series = models.map(function (m) {
      return {
        name: m.model, type: "line", smooth: metric === "rank" ? 0.3 : false, symbolSize: 7, connectNulls: false,
        stack: metric === "share" ? "s" : undefined, areaStyle: metric === "share" ? { opacity: 0.35 } : undefined,
        data: m.periods.map(function (p) {
          if (!p.rank) return null;
          max = Math.max(max, p.rank);
          return { value: metric === "rank" ? p.rank : metric === "share" ? p.share_percent : p.tracked_usd, p: p };
        }),
      };
    });
    // The bump chart names each model at its last point. ECharts' endLabel sits on the last period,
    // and a model missing there has no place for it (NaN), so the label goes on the point itself.
    if (metric === "rank") series.forEach(function (s) {
      for (var i = s.data.length - 1; i >= 0; i--) {
        if (s.data[i]) {
          s.data[i].label = { show: true, position: "right", distance: 8, formatter: "{a}", fontSize: 11, color: css("--text"), textBorderWidth: 0 };
          break;
        }
      }
    });
    var opt = merge(base(), {
      grid: { right: metric === "rank" ? 110 : 16, top: 20, bottom: metric === "rank" ? 24 : 48 },
      legend: { show: metric !== "rank", type: "scroll" },
      xAxis: { type: "category", data: labels, boundaryGap: false, offset: metric === "rank" ? 14 : 0 },
      yAxis: metric === "rank"
        ? { type: "value", inverse: true, min: 1, max: Math.max(max, 2), interval: 1, axisLabel: { formatter: "#{value}" } }
        : metric === "share" ? { type: "value", max: 100, axisLabel: { formatter: "{value}%" } } : money({ type: "value" }),
      tooltip: {
        formatter: function (ps) {
          var i = ps[0] ? ps[0].dataIndex : 0, per = r.periods[i] || "";
          return tipHTML(short(per), ps.filter(function (x) { return x.data; }).sort(function (a, b) { return a.data.p.rank - b.data.p.rank; }).map(function (x) {
            var p = x.data.p;
            return { color: color(x), label: "#" + p.rank + " " + x.seriesName, value: usd(p.tracked_usd), note: p.share_percent + "% · " + p.active_users + (p.active_users === 1 ? " user" : " users") };
          }));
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
    var hasSpend = (data.series || []).some(function (s) { return (s.daily || []).some(function (v) { return v > 0; }); });
    var hasTrend = (data.trend || []).some(function (m) { return m.tracked_usd > 0; });
    var hasMonthlyRank = !!(data.monthly && (data.monthly.models || []).length);
    var hasDailyRank = !!(data.daily && (data.daily.models || []).length);
    var empty = kind === "trend" ? !hasTrend : kind === "rank" ? !(hasMonthlyRank || hasDailyRank) : !hasSpend;
    var plot = card.querySelector(".plot");
    if (empty || !plot) {
      card.querySelectorAll(".seg").forEach(function (s) { s.hidden = true; });
      return;
    }
    card.querySelectorAll(".seg button[aria-pressed=true]").forEach(function (b) { st[b.parentNode.getAttributeNames().filter(function (a) { return a.indexOf("data-") === 0; })[0].slice(5)] = b.getAttribute("data-v"); });
    if (kind === "rank" && !hasMonthlyRank && hasDailyRank) {
      st.period = "daily";
      card.querySelectorAll(".seg[data-period] button").forEach(function (x) { x.setAttribute("aria-pressed", x.getAttribute("data-v") === "daily" ? "true" : "false"); });
      card.querySelectorAll("table[data-for]").forEach(function (t) { t.hidden = t.getAttribute("data-for") !== "daily-" + (st.metric || "rank"); });
    }
    card.classList.add("drawn");
    var chart = echarts.init(plot, null, { renderer: "svg" });
    function draw() { chart.setOption(builders[kind](data, st, plot), true); }
    draw();
    charts.push({ chart: chart, draw: draw });
    // A trend bar opens its month: data-monthlink is the page's URL without a month (monthLink).
    var href = card.getAttribute("data-monthlink");
    if (kind === "trend" && href) chart.on("click", function (p) { location.href = href + "month=" + data.trend[p.dataIndex].month; });
    card.querySelectorAll(".seg").forEach(function (seg) {
      var key = seg.getAttributeNames().filter(function (a) { return a.indexOf("data-") === 0; })[0].slice(5);
      seg.addEventListener("click", function (e) {
        var b = e.target.closest("button");
        if (!b) return;
        seg.querySelectorAll("button").forEach(function (x) { x.setAttribute("aria-pressed", x === b ? "true" : "false"); });
        st[key] = b.getAttribute("data-v");
        if (key === "view") {
          card.classList.toggle("as-table", st.view === "table");
          if (st.view === "chart") { chart.resize(); draw(); }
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

  // Copy buttons: data-copy names the element whose text they copy; data-copy-text copies its
  // attribute value directly (used by principal chips for click-to-copy ARN).
  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(text);
    }
    return new Promise(function (resolve, reject) {
      var ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      try {
        var ok = document.execCommand("copy");
        document.body.removeChild(ta);
        if (ok) resolve(); else reject(new Error("copy failed"));
      } catch (e) {
        document.body.removeChild(ta);
        reject(e);
      }
    });
  }

  function copyButtons() {
    document.querySelectorAll("[data-copy]").forEach(function (b) {
      if (!navigator.clipboard) return;
      b.hidden = false;
      b.addEventListener("click", function () {
        var id = b.getAttribute("data-copy"), src = document.getElementById(id);
        var say = document.querySelector('[data-copied="' + id + '"]');
        navigator.clipboard.writeText(src.textContent).then(function () {
          b.textContent = "Copied";
          if (say) say.textContent = "Copied to the clipboard";
          setTimeout(function () { b.textContent = "Copy"; if (say) say.textContent = ""; }, 2000);
        });
      });
    });
    var live = document.getElementById("sr-live");
    document.querySelectorAll("[data-copy-text]").forEach(function (b) {
      b.addEventListener("click", function () {
        var text = b.getAttribute("data-copy-text");
        if (!text) return;
        copyText(text).then(function () {
          b.classList.add("copied");
          if (live) live.textContent = "Copied ARN to clipboard";
          clearTimeout(b._copyTimer);
          b._copyTimer = setTimeout(function () {
            b.classList.remove("copied");
            if (live) live.textContent = "";
          }, 1800);
        }).catch(function () {});
      });
    });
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

  // The account menu and the Needs attention list (details elements): aria-expanded on the summary,
  // Esc and a click outside close them, and opening one closes the other.
  function menu(d) {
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

  // Search (the top bar's button, or Cmd/Ctrl+K): a combobox over the scope's setups, accounts,
  // users and models, loaded once from /api/search; arrows move, Enter opens, Esc closes.
  function find() {
    var open = document.getElementById("find-open"), dlg = document.getElementById("find");
    if (!open || !dlg || !dlg.showModal) return;
    var input = document.getElementById("find-q"), list = document.getElementById("find-list"), hint = document.getElementById("find-hint");
    var items = null, hits = [], active = -1;
    open.hidden = false;
    if (/Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent)) open.querySelector("kbd").textContent = "⌘K";
    function load() {
      if (items) return;
      items = [];
      hint.textContent = "Loading…";
      fetch("/api/search", { credentials: "same-origin", headers: { Accept: "application/json" } })
        .then(function (r) { return r.ok ? r.json() : Promise.reject(r.status); })
        .then(function (d) { items = d.items || []; render(); })
        .catch(function () { items = null; hint.textContent = "Search isn't available right now. Try again later."; });
    }
    // Names starting with the text first, then names containing it, then details containing it.
    function score(it, q) {
      var l = it.label.toLowerCase();
      if (l.indexOf(q) === 0) return 0;
      if (l.indexOf(q) > 0) return 1;
      return (it.sub || "").toLowerCase().indexOf(q) >= 0 ? 2 : -1;
    }
    function mark() {
      Array.prototype.forEach.call(list.children, function (li, i) { li.setAttribute("aria-selected", String(i === active)); });
      if (active >= 0) {
        input.setAttribute("aria-activedescendant", "find-o" + active);
        list.children[active].scrollIntoView({ block: "nearest" });
      } else input.removeAttribute("aria-activedescendant");
    }
    function render() {
      if (!items) return;
      var q = input.value.trim().toLowerCase(), scored = [];
      if (q) items.forEach(function (it, i) { var s = score(it, q); if (s >= 0) scored.push([s, i, it]); });
      scored.sort(function (a, b) { return a[0] - b[0] || a[1] - b[1]; });
      hits = scored.slice(0, 12).map(function (h) { return h[2]; });
      list.textContent = "";
      hits.forEach(function (it, i) {
        var li = document.createElement("li"), k = document.createElement("span"), l = document.createElement("span"), s = document.createElement("span");
        li.id = "find-o" + i; li.setAttribute("role", "option");
        k.className = "k"; k.textContent = it.kind;
        l.className = "l"; l.textContent = it.label;
        s.className = "s"; s.textContent = it.sub || "";
        li.append(k, l, s);
        li.addEventListener("mousemove", function () { if (active !== i) { active = i; mark(); } });
        li.addEventListener("click", function () { go(i); });
        list.append(li);
      });
      active = hits.length ? 0 : -1;
      mark();
      input.setAttribute("aria-expanded", String(hits.length > 0));
      hint.textContent = !q ? "Type a setup, account, email or model." :
        hits.length ? (scored.length > hits.length ? "Top " + hits.length + " of " + scored.length : hits.length + (hits.length === 1 ? " result" : " results")) + " · ↑ ↓ to move, Enter to open" :
          "Nothing in your scope matches.";
    }
    function go(i) {
      var to = withFilters(hits[i].href);
      dlg.close();
      location.href = to;
    }
    function show() {
      if (dlg.open) return;
      document.querySelectorAll("details[open]").forEach(function (d) { d.open = false; });
      input.value = "";
      dlg.showModal();
      load();
      render();
      input.focus();
    }
    open.addEventListener("click", show);
    document.addEventListener("keydown", function (e) {
      if ((e.metaKey || e.ctrlKey) && !e.altKey && (e.key === "k" || e.key === "K")) {
        e.preventDefault();
        if (dlg.open) dlg.close(); else show();
      }
    });
    input.addEventListener("input", render);
    input.addEventListener("keydown", function (e) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        if (!hits.length) return;
        active = (active + (e.key === "ArrowDown" ? 1 : hits.length - 1)) % hits.length;
        mark();
      } else if (e.key === "Enter" && active >= 0) {
        e.preventDefault();
        go(active);
      }
    });
    dlg.addEventListener("close", function () { input.setAttribute("aria-expanded", "false"); open.focus(); });
    // A click on the backdrop (the dialog itself, outside its content) closes it.
    dlg.addEventListener("click", function (e) { if (e.target === dlg) dlg.close(); });
  }

  // #find=<text> (from Search): fill the page's table search with it, or mark the first row with it.
  function findHash() {
    var m = /^#find=(.*)$/.exec(location.hash);
    if (!m) return;
    var text = decodeURIComponent(m[1].replace(/\+/g, " "));
    var box = document.querySelector("input[data-search]");
    if (box) { box.value = text; box.dispatchEvent(new Event("input")); }
    document.querySelectorAll("tr.hit").forEach(function (r) { r.classList.remove("hit"); });
    var row = Array.prototype.find.call(document.querySelectorAll("table[data-table] tbody tr"), function (r) { return !r.hidden && r.textContent.indexOf(text) >= 0; });
    if (row) { row.classList.add("hit"); row.scrollIntoView({ block: "center" }); }
  }

  // In-app Back / Forward buttons in the top bar: move through visited pages of this app only
  // (never off-site or back to sign-in), keeping query-string filter/month/sort changes as steps.
  function histNav() {
    var wrap = document.getElementById("histnav"), back = document.getElementById("hist-back"), fwd = document.getElementById("hist-fwd");
    var key = "bedrock-fleet:hist", dirKey = "bedrock-fleet:hist-dir", max = 50;
    function clearHist() {
      try { sessionStorage.removeItem(key); sessionStorage.removeItem(dirKey); } catch (e) {}
    }
    document.querySelectorAll('form[action="/logout"]').forEach(function (f) {
      f.addEventListener("submit", clearHist);
    });
    if (!wrap || !back || !fwd) return;
    if (/(?:^|;\s*)bedrock_fleet_fresh_login=1(?:;|$)/.test(document.cookie)) {
      document.cookie = "bedrock_fleet_fresh_login=; Path=/; Max-Age=0; SameSite=Lax" + (location.protocol === "https:" ? "; Secure" : "");
      clearHist();
    }
    function allowed(path) {
      return path && path.charAt(0) === "/" && path.charAt(1) !== "/" &&
        !/^\/(login|logout|callback|auth)(\/|\?|$)/.test(path);
    }
    function read() {
      try {
        var st = JSON.parse(sessionStorage.getItem(key) || "null");
        if (st && Array.isArray(st.s) && typeof st.i === "number") return st;
      } catch (e) {}
      return { s: [], i: -1 };
    }
    function write(st) { try { sessionStorage.setItem(key, JSON.stringify(st)); } catch (e) {} }
    function here() { return location.pathname + location.search; }
    function navEntryMatches(delta, target) {
      try {
        if (!window.navigation || !navigation.entries || !navigation.currentEntry) return false;
        var entries = navigation.entries(), idx = navigation.currentEntry.index + delta;
        if (idx < 0 || idx >= entries.length || !entries[idx].url) return false;
        var u = new URL(entries[idx].url);
        return u.origin === location.origin && (u.pathname + u.search) === target;
      } catch (e) { return false; }
    }
    function sync(record) {
      var st = read(), cur = here();
      if (record && allowed(cur)) {
        var dir = "";
        try { dir = sessionStorage.getItem(dirKey) || ""; sessionStorage.removeItem(dirKey); } catch (e) {}
        var navType = "";
        try { var e = performance.getEntriesByType("navigation")[0]; navType = e ? e.type : ""; } catch (e) {}
        if (dir === "back" && st.i > 0 && st.s[st.i - 1] === cur) st.i--;
        else if (dir === "fwd" && st.i + 1 < st.s.length && st.s[st.i + 1] === cur) st.i++;
        else if (navType === "back_forward" && st.i > 0 && st.s[st.i - 1] === cur) st.i--;
        else if (navType === "back_forward" && st.i + 1 < st.s.length && st.s[st.i + 1] === cur) st.i++;
        else if (st.i >= 0 && st.s[st.i] === cur) { /* reload or same URL */ }
        else {
          st.s = st.s.slice(0, st.i + 1);
          st.s.push(cur);
          if (st.s.length > max) st.s = st.s.slice(st.s.length - max);
          st.i = st.s.length - 1;
        }
        write(st);
      }
      back.disabled = !(st.i > 0);
      fwd.disabled = !(st.i >= 0 && st.i < st.s.length - 1);
      wrap.hidden = false;
    }
    back.addEventListener("click", function () {
      var st = read();
      if (st.i <= 0) return;
      var target = st.s[st.i - 1];
      if (!allowed(target)) return;
      try { sessionStorage.setItem(dirKey, "back"); } catch (e) {}
      if (navEntryMatches(-1, target)) history.back();
      else location.assign(target);
    });
    fwd.addEventListener("click", function () {
      var st = read();
      if (st.i < 0 || st.i >= st.s.length - 1) return;
      var target = st.s[st.i + 1];
      if (!allowed(target)) return;
      try { sessionStorage.setItem(dirKey, "fwd"); } catch (e) {}
      if (navEntryMatches(1, target)) history.forward();
      else location.assign(target);
    });
    sync(true);
    window.addEventListener("pageshow", function (e) { if (e.persisted) sync(true); });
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
      charts.forEach(function (c) { c.chart.resize(); c.draw(); });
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

  // Configuration card Fields / YAML toggle (global admins only).
  function configToggle() {
    document.querySelectorAll("[data-cfg-mode]").forEach(function (seg) {
      var card = seg.closest("section");
      if (!card) return;
      var btns = seg.querySelectorAll("button[data-v]");
      var panels = card.querySelectorAll("[data-cfg-panel]");
      btns.forEach(function (b) {
        b.addEventListener("click", function () {
          var v = b.getAttribute("data-v");
          btns.forEach(function (x) { x.setAttribute("aria-pressed", String(x === b)); });
          panels.forEach(function (p) { p.hidden = p.getAttribute("data-cfg-panel") !== v; });
        });
      });
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    document.addEventListener("mouseover", tip);
    document.addEventListener("focusin", tip);
    // Which input moved focus last, for disclosures' focus ring (app.css).
    var root = document.documentElement;
    document.addEventListener("pointerdown", function () { root.dataset.input = "pointer"; }, true);
    document.addEventListener("keydown", function () { delete root.dataset.input; }, true);
    document.querySelectorAll("details.menu-wrap, details.pop").forEach(menu);
    document.addEventListener("toggle", function (e) {
      if (e.target.open) document.querySelectorAll("details.menu-wrap[open], details.pop[open]").forEach(function (d) { if (d !== e.target) d.open = false; });
    }, true);
    find();
    histNav();
    theme();
    copyButtons();
    configToggle();
    rail();
    // Changing Group clears Account and Setup so a setup from the previous group isn't submitted.
    document.querySelectorAll("form.filters select[name=group]").forEach(function (grp) {
      grp.addEventListener("change", function () {
        ["account", "id"].forEach(function (name) {
          var ctl = grp.form.querySelector("[name=" + name + "]");
          if (ctl) ctl.value = "";
        });
      });
    });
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
    // A new month drops a compare month that was only the default (the month before the old one)
    // or that is the new month itself, so the server compares with the month before the new one.
    document.querySelectorAll("form.filters select[name=month]").forEach(function (mon) {
      mon.addEventListener("change", function () {
        mon.form.querySelectorAll("select[name=compare]").forEach(function (c) {
          if (c.hasAttribute("data-auto") || c.value === mon.value) c.disabled = true;
        });
      });
    });
    // Filters apply as soon as they change: selects and checkboxes at once, text boxes when they
    // lose focus or on Enter (a change event), not per keystroke. The page comes back with the
    // same control focused and at the same scroll position.
    var back = null;
    try { back = JSON.parse(sessionStorage.getItem("refilter") || "null"); sessionStorage.removeItem("refilter"); } catch (e) {}
    // Empty fields (an "All" option, a cleared date) stay out of the URL: /audit?event=denied, not
    // /audit?event=denied&role=&person=. Without JS the form submits them all, which also works.
    function go(f) {
      var q = new URLSearchParams();
      new FormData(f).forEach(function (v, k) { if (v !== "") q.append(k, v); });
      var qs = q.toString();
      location.assign((f.getAttribute("action") || location.pathname) + (qs ? "?" + qs : ""));
    }
    document.querySelectorAll("form[data-autosubmit]").forEach(function (f) {
      f.addEventListener("submit", function (e) { e.preventDefault(); go(f); });
      f.querySelectorAll("select, input:not([type=hidden])").forEach(function (c) {
        c.addEventListener("change", function () {
          try { sessionStorage.setItem("refilter", JSON.stringify({ path: location.pathname, name: c.name, y: window.scrollY })); } catch (e) {}
          go(f);
        });
        if (back && back.path === location.pathname && c.name === back.name) {
          c.focus({ preventScroll: true });
          window.scrollTo(0, back.y);
        }
      });
    });
    document.querySelectorAll("[data-chart]").forEach(setup);
    document.querySelectorAll("table[data-table]").forEach(table);
    findHash();
    window.addEventListener("hashchange", findHash);
    var t;
    window.addEventListener("resize", function () {
      clearTimeout(t);
      t = setTimeout(function () { charts.forEach(function (c) { c.chart.resize(); c.draw(); }); }, 150);
    });
  });
})();
