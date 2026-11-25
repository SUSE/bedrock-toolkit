// Runs in <head>, before the first paint: marks JS as on and applies a saved theme.
(function () {
  var d = document.documentElement;
  d.classList.remove("nojs");
  d.classList.add("js");
  try {
    var t = localStorage.getItem("theme");
    if (t === "light" || t === "dark") d.setAttribute("data-theme", t);
  } catch (e) {}
})();
