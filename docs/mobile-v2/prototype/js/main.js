/* Boot: theme, frame, tabs, guide, clock, and the simulation. */
(function () {
  const M = window.M;
  let saved = null;
  try { saved = localStorage.getItem("mako-v2-theme"); } catch (_) { /* private mode */ }
  M.setTheme(saved === "light" ? "light" : "dark");

  M.fitDevice();
  addEventListener("resize", () => M.fitDevice());

  M.nav.init();
  M.renderGuide();

  const clock = () => { const d = new Date(); M.$("#sbTime").textContent = `${d.getHours()}:${String(d.getMinutes()).padStart(2, "0")}`; };
  clock();
  setInterval(clock, 20000);

  // A working session shows a turn in flight the first time it is opened.
  const push = M.nav.push.bind(M.nav);
  M.nav.push = (name, params, from) => {
    const entry = push(name, params, from);
    if (name === "session" && M.session(params.id)?.status === "working" && params.id === "s1") M.sim.ambient(params.id);
    return entry;
  };

  M.sim.start();
})();
