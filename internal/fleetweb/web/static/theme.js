// Runs in <head>, before the first paint: marks JS as on and applies the saved theme and sidebar.
(function () {
  var d = document.documentElement;
  d.classList.remove("nojs");
  d.classList.add("js");
  try {
    var t = localStorage.getItem("theme");
    if (t === "light" || t === "dark") d.setAttribute("data-theme", t);
    if (localStorage.getItem("sidebar") === "rail") d.classList.add("rail");
  } catch (e) {}
})();
