/*
 * Icons: 24-unit outlines drawn with a 1.8 stroke and round joins, and the
 * agents' own glyphs as the Android app bundles them
 * (app/android/app/src/main/res/drawable/ic_agent_*.xml).
 */
(function () {
  const stroke = (d, extra = "") =>
    `<svg class="ic" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" ${extra}>${d}</svg>`;
  const fill = (d) => `<svg class="ic" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">${d}</svg>`;

  const I = {
    // navigation
    now: stroke('<path d="M4 13.5 9.5 4l1.8 7H20l-5.5 9.5-1.8-7Z"/>'),
    inbox: stroke('<path d="M3.5 13.5 6 5.5h12l2.5 8v4a1.5 1.5 0 0 1-1.5 1.5H5a1.5 1.5 0 0 1-1.5-1.5Z"/><path d="M3.5 13.5H8.500a3.5 3.5 0 0 0 7 0h5"/>'),
    projects: stroke('<rect x="3.5" y="3.5" width="7" height="7" rx="2"/><rect x="13.5" y="3.5" width="7" height="7" rx="2"/><rect x="3.5" y="13.5" width="7" height="7" rx="2"/><rect x="13.5" y="13.5" width="7" height="7" rx="2"/>'),
    fleet: stroke('<rect x="3" y="4.5" width="18" height="11.5" rx="2.2"/><path d="M8.5 20h7M12 16v4"/>'),
    settings: stroke('<path d="M3.500 8h8.300M17.200 8h3.300M3.500 16h3.300M12.200 16h8.300"/><circle cx="14.500" cy="8" r="2.700"/><circle cx="9.500" cy="16" r="2.700"/>'),
    via: stroke('<circle cx="4.500" cy="12" r="2.200"/><circle cx="19.500" cy="12" r="2.200"/><path d="M6.700 12h10.600"/><path d="M12 8.500v7"/>'),
    plus: stroke('<path d="M12 5v14M5 12h14"/>'),
    back: stroke('<path d="m14.5 5.5-6.5 6.5 6.5 6.5"/>'),
    chevron: stroke('<path d="m9.5 5.5 6.5 6.5-6.5 6.5"/>'),
    down: stroke('<path d="m5.5 9.5 6.5 6.5 6.5-6.5"/>'),
    up: stroke('<path d="m5.5 14.5 6.5-6.5 6.5 6.5"/>'),
    close: stroke('<path d="M6 6l12 12M18 6 6 18"/>'),
    more: fill('<circle cx="5.5" cy="12" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="18.5" cy="12" r="1.7"/>'),
    search: stroke('<circle cx="11" cy="11" r="6.5"/><path d="m16 16 4.5 4.5"/>'),
    // actions
    check: stroke('<path d="m5 12.5 4.5 4.5L19 7.5"/>'),
    checks: stroke('<path d="m2.5 12.5 4 4 8-9M11.5 15l1.5 1.5 8.5-9"/>'),
    x: stroke('<path d="M7 7l10 10M17 7 7 17"/>'),
    send: stroke('<path d="M12 19V5.500M6 11l6-6 6 6"/>'),
    stop: fill('<rect x="7" y="7" width="10" height="10" rx="2.5"/>'),
    mic: stroke('<rect x="9" y="3.5" width="6" height="11" rx="3"/><path d="M5.5 11.5a6.5 6.5 0 0 0 13 0M12 18v3"/>'),
    attach: stroke('<path d="m20 11.5-7.8 7.8a5 5 0 0 1-7.1-7.1l8-8a3.4 3.4 0 0 1 4.8 4.8l-7.9 7.9a1.7 1.7 0 0 1-2.4-2.4l7.2-7.2"/>'),
    image: stroke('<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><circle cx="9" cy="10" r="1.6"/><path d="m4.5 17.5 5-4.5 3.5 3 2.5-2 4 3.5"/>'),
    slash: stroke('<rect x="3.5" y="3.5" width="17" height="17" rx="4"/><path d="m10 16 4-8"/>'),
    at: stroke('<circle cx="12" cy="12" r="3.5"/><path d="M15.5 8.5v4.700a2.4 2.4 0 0 0 4.8 0V12a8.3 8.3 0 1 0-3.3 6.6"/>'),
    sparkle: stroke('<path d="M12 3.5 13.8 9l5.7 1.8-5.7 1.8L12 18l-1.8-5.4-5.7-1.8L10.2 9Z"/><path d="M19 16.5v4M17 18.5h4"/>'),
    pin: stroke('<path d="M9 4h6l-1 6 3.5 3.5h-11L10 10Z"/><path d="M12 13.5V20"/>'),
    edit: stroke('<path d="M4 20h4L19.5 8.5a2.1 2.1 0 0 0-3-3L5 17Z"/><path d="m14.5 7.5 3 3"/>'),
    trash: stroke('<path d="M4.5 7h15M9.5 7V4.500h5V7M6.5 7l.8 12.5h9.400L17.5 7"/>'),
    moon: stroke('<path d="M19.5 14.5A8 8 0 0 1 9.5 4.5a8 8 0 1 0 10 10Z"/>'),
    sun: stroke('<circle cx="12" cy="12" r="4"/><path d="M12 2.5v2M12 19.5v2M2.5 12h2M19.5 12h2M5.3 5.3l1.4 1.4M17.3 17.3l1.4 1.4M5.3 18.7l1.4-1.4M17.3 6.7l1.4-1.4"/>'),
    bell: stroke('<path d="M6 16.5V11a6 6 0 0 1 12 0v5.500l1.5 2h-15Z"/><path d="M10 20.5a2.2 2.2 0 0 0 4 0"/>'),
    copy: stroke('<rect x="8.5" y="8.5" width="11" height="11" rx="2.5"/><path d="M15.5 5.5v-1a1 1 0 0 0-1-1h-9a1 1 0 0 0-1 1v9a1 1 0 0 0 1 1h1"/>'),
    undo: stroke('<path d="M8.5 5 4.5 9l4 4"/><path d="M4.5 9h9a6 6 0 0 1 0 12h-3"/>'),
    refresh: stroke('<path d="M4.5 12a7.5 7.5 0 0 1 13-5l2 2M19.5 4.5V9H15"/><path d="M19.5 12a7.5 7.5 0 0 1-13 5l-2-2M4.5 19.5V15H9"/>'),
    qr: stroke('<rect x="3.5" y="3.5" width="6.5" height="6.5" rx="1.2"/><rect x="14" y="3.5" width="6.5" height="6.5" rx="1.2"/><rect x="3.5" y="14" width="6.5" height="6.5" rx="1.2"/><path d="M14 14h2.500v2.500H14zM18 18h2.500v2.500H18zM18 14h2.500M14 18.5V20.5"/>'),
    link: stroke('<path d="M10 14a4 4 0 0 0 5.7 0l3-3A4 4 0 0 0 13 5.3l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3A4 4 0 0 0 11 18.7l1-1"/>'),
    // objects
    chat: stroke('<path d="M4.5 6.5a2.5 2.5 0 0 1 2.5-2.5h10a2.5 2.5 0 0 1 2.5 2.5v7a2.5 2.5 0 0 1-2.5 2.5h-5l-4.5 3.5V16H7a2.5 2.5 0 0 1-2.5-2.5Z"/>'),
    terminal: stroke('<rect x="3" y="4.5" width="18" height="15" rx="2.8"/><path d="m7.5 9.5 3 2.5-3 2.5M13 14.5h3.5"/>'),
    diff: stroke('<path d="M12 3.5v7M8.5 7h7M8.5 17.5h7"/><rect x="3.5" y="3" width="17" height="18" rx="3" opacity="0"/><path d="M5 13h14" opacity=".45"/>'),
    file: stroke('<path d="M6.5 3.5h7l4.5 4.5V19a1.5 1.5 0 0 1-1.5 1.5h-10A1.5 1.5 0 0 1 5 19V5a1.5 1.5 0 0 1 1.5-1.5Z"/><path d="M13.5 3.5V8H18"/>'),
    folder: stroke('<path d="M3.5 7a2 2 0 0 1 2-2h4l2 2.5h7a2 2 0 0 1 2 2V17a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2Z"/>'),
    branch: stroke('<circle cx="7" cy="5.5" r="2.2"/><circle cx="7" cy="18.5" r="2.2"/><circle cx="17" cy="8" r="2.2"/><path d="M7 7.7v8.600M17 10.2c0 3.3-4 3-7.5 4.5"/>'),
    worktree: stroke('<path d="M12 21v-7M12 14 7 9.5M12 14l5-4.5"/><circle cx="12" cy="5" r="2.2"/><circle cx="6" cy="8.5" r="1.8"/><circle cx="18" cy="8.5" r="1.8"/>'),
    agents: stroke('<circle cx="12" cy="6" r="2.5"/><circle cx="5.5" cy="17.5" r="2.5"/><circle cx="18.5" cy="17.5" r="2.5"/><path d="M12 8.5v3.500M12 12l-5 3.5M12 12l5 3.5"/>'),
    cpu: stroke('<rect x="6.5" y="6.5" width="11" height="11" rx="2"/><path d="M10 3.5v3M14 3.5v3M10 17.5v3M14 17.5v3M3.5 10h3M3.5 14h3M17.5 10h3M17.5 14h3"/>'),
    port: stroke('<circle cx="12" cy="12" r="8.5"/><path d="M3.5 12h17M12 3.5c2.5 2.5 3.5 5.3 3.5 8.5s-1 6-3.5 8.5c-2.5-2.5-3.5-5.3-3.5-8.5S9.5 6 12 3.5Z"/>'),
    shield: stroke('<path d="M12 3.5 19 6v6c0 4.2-2.8 7.3-7 8.5-4.2-1.2-7-4.3-7-8.5V6Z"/>'),
    shieldCheck: stroke('<path d="M12 3.5 19 6v6c0 4.2-2.8 7.3-7 8.5-4.2-1.2-7-4.3-7-8.5V6Z"/><path d="m8.8 12 2.3 2.3 4.2-4.6"/>'),
    key: stroke('<circle cx="8" cy="15.5" r="4"/><path d="m11 12.5 8.5-8.5M16 7.5l2.5 2.5"/>'),
    target: stroke('<circle cx="12" cy="12" r="8.5"/><circle cx="12" cy="12" r="4.5"/><circle cx="12" cy="12" r=".8" fill="currentColor"/>'),
    rewind: stroke('<path d="M4 12a8 8 0 1 0 2.6-5.9L4 8.5"/><path d="M4 4v4.500h4.500M12 8v4.500l3 1.8"/>'),
    fork: stroke('<circle cx="6.5" cy="5.5" r="2.2"/><circle cx="17.5" cy="5.5" r="2.2"/><circle cx="12" cy="18.5" r="2.2"/><path d="M6.5 7.7c0 4 5.5 3.3 5.5 8.6M17.5 7.7c0 4-5.5 3.3-5.5 8.6"/>'),
    swap: stroke('<path d="M4 8.5h14.500L15 5M20 15.5H5.500L9 19"/>'),
    sleep: stroke('<path d="M8.5 4.5h5.500l-5.5 6.5h5.500M15.5 13h4.500l-4.5 5.5h4.5"/>'),
    side: stroke('<path d="M4.5 5.5h9a2 2 0 0 1 2 2v4a2 2 0 0 1-2 2H9l-3 2.5V13.500H4.5"/><path d="M18 10.5h1.500v6H18v2l-2.5-2H12"/>'),
    routine: stroke('<circle cx="12" cy="12.5" r="7.5"/><path d="M12 8.5v4l2.8 1.7M9 2.5h6"/>'),
    panel: stroke('<rect x="3.5" y="4" width="17" height="16" rx="2.8"/><path d="M3.5 9.5h17M9.5 9.5V20"/>'),
    usage: stroke('<path d="M4 19.5h16M7 16v-4.5M12 16V6M17 16V9.5"/>'),
    globe: stroke('<circle cx="12" cy="12" r="8.5"/><path d="M3.5 12h17"/>'),
    phone: stroke('<rect x="7" y="2.5" width="10" height="19" rx="2.6"/><path d="M10.5 18.5h3"/>'),
    server: stroke('<rect x="3.5" y="4" width="17" height="6.5" rx="2"/><rect x="3.5" y="13.5" width="17" height="6.5" rx="2"/><path d="M7 7.3h.01M7 16.8h.01M11 7.3h6M11 16.8h6"/>'),
    laptop: stroke('<rect x="4.5" y="5" width="15" height="10.5" rx="2"/><path d="M2.5 19h19"/>'),
    cloud: stroke('<path d="M7 18.5a4.5 4.5 0 0 1-.6-8.96 6 6 0 0 1 11.5 1.5A3.8 3.8 0 0 1 17.5 18.5Z"/>'),
    bolt: stroke('<path d="M13 3 5.5 13.5H11L10 21l8-11h-5.5Z"/>'),
    clock: stroke('<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>'),
    warn: stroke('<path d="M12 4 21 19.5H3Z"/><path d="M12 10v4.500M12 17.2v.1"/>'),
    question: stroke('<circle cx="12" cy="12" r="8.5"/><path d="M9.5 9.5a2.6 2.6 0 1 1 3.6 2.4c-.7.4-1.1.9-1.1 1.8M12 16.8v.1"/>'),
    plan: stroke('<path d="M8 6h11M8 12h11M8 18h7"/><path d="m3.5 6 .9.9L6 5.2M3.5 12l.9.9L6 11.2"/><circle cx="4.7" cy="18" r=".9"/>'),
    merge: stroke('<circle cx="6.5" cy="5.5" r="2.2"/><circle cx="6.5" cy="18.5" r="2.2"/><circle cx="17.5" cy="12" r="2.2"/><path d="M6.5 7.7v8.600M6.5 7.7c0 3 3.5 4.3 8.8 4.3"/>'),
    keyboard: stroke('<rect x="2.5" y="6" width="19" height="12" rx="2.5"/><path d="M6.5 10h.01M10 10h.01M13.5 10h.01M17 10h.01M7 14h10"/>'),
    paste: stroke('<rect x="5.5" y="5" width="13" height="16" rx="2.5"/><path d="M9 5V3.500h6V5M9 11h6M9 15h4"/>'),
    expand: stroke('<path d="M9 4.5H4.500V9M15 4.5h4.500V9M9 19.5H4.500V15M15 19.5h4.500V15"/>'),
    eye: stroke('<path d="M2.5 12S6 5.5 12 5.5 21.5 12 21.5 12 18 18.5 12 18.5 2.5 12 2.5 12Z"/><circle cx="12" cy="12" r="2.8"/>'),
    lock: stroke('<rect x="5" y="10.5" width="14" height="10" rx="2.5"/><path d="M8 10.5V8a4 4 0 0 1 8 0v2.5"/>'),
    wifi: stroke('<path d="M3 9.5a13 13 0 0 1 18 0M6 13a8.5 8.5 0 0 1 12 0M9.2 16.3a4 4 0 0 1 5.6 0"/><circle cx="12" cy="19.3" r=".9" fill="currentColor"/>'),
    relay: stroke('<circle cx="5" cy="12" r="2.2"/><circle cx="19" cy="12" r="2.2"/><circle cx="12" cy="6" r="2.2"/><path d="M6.8 10.6 10.3 7.4M13.7 7.4l3.5 3.2"/>'),
    info: stroke('<circle cx="12" cy="12" r="8.5"/><path d="M12 11v5.500M12 7.7v.1"/>'),
    download: stroke('<path d="M12 4v11M7 10.5l5 5 5-5M4.5 19.5h15"/>'),
    layers: stroke('<path d="m12 3.5 8.5 4.5-8.5 4.5L3.5 8Z"/><path d="m3.5 12.5 8.5 4.5 8.5-4.5M3.5 16.5 12 21l8.5-4.5" opacity=".55"/>'),
    grip: fill('<circle cx="9" cy="7" r="1.3"/><circle cx="15" cy="7" r="1.3"/><circle cx="9" cy="12" r="1.3"/><circle cx="15" cy="12" r="1.3"/><circle cx="9" cy="17" r="1.3"/><circle cx="15" cy="17" r="1.3"/>'),
    play: fill('<path d="M8 5.5v13l11-6.5Z"/>'),
    kanban: stroke('<rect x="3.5" y="4" width="4.8" height="13" rx="1.5"/><rect x="9.6" y="4" width="4.8" height="16" rx="1.5"/><rect x="15.7" y="4" width="4.8" height="9" rx="1.5"/>'),
    comment: stroke('<path d="M4.5 6.5a2.5 2.5 0 0 1 2.5-2.5h10a2.5 2.5 0 0 1 2.5 2.5v7a2.5 2.5 0 0 1-2.5 2.5h-5l-4.5 3.5V16H7a2.5 2.5 0 0 1-2.5-2.5Z"/><path d="M8.5 8.5h7M8.5 11.5h4.5"/>'),

    // the mark
    mako: `<svg class="ic mark" viewBox="28 30 52 48" aria-hidden="true"><path fill="url(#mk)" d="M41.14,34.08 L58.04,42.86 Q59.3,43.58 60.62,42.86 L76.01,34.33 C77.51,33.42 78.17,33.84 77.87,35.41 C77.33,40.82 74.63,45.93 72.76,51.16 C71.5,55 72.28,58.55 72.58,62.64 C72.88,65.22 72.1,66.73 70.96,66.37 C70.18,66.24 69.94,65.52 69.34,64.5 C66.51,59.39 63.39,56.63 59.6,54.58 C55.57,52.42 50.04,50.8 46.68,48.33 C43.19,45.45 40.66,40.82 39.82,35.89 C39.4,34.27 39.82,33.48 41.14,34.08 Z"/><path fill="url(#mk)" d="M36.82,43.16 C39.46,47.43 40.6,49.83 43.25,52.06 C46.07,54.4 50.16,56.15 54.67,58.13 C58.34,59.81 60.08,61.14 62,63.9 C64.41,67.15 65.97,70.87 66.75,72.5 C67.35,74 66.45,74.3 65.13,73.58 L49.5,65.82 Q48.18,65.22 47.1,65.82 L32.85,74.12 C31.35,75.02 30.57,74.66 30.81,72.98 C31.41,69.49 33.15,64.56 34.23,59.15 C35.07,55.79 34.89,53.68 34.71,50.5 L34.29,45.03 C34.11,43.46 34.65,42.32 35.55,42.26 C36.16,42.26 36.46,42.62 36.82,43.16 Z"/></svg>`,
  };

  // Agent glyphs, each with the colour its family is shown in.
  const A = {
    claude: { color: "#e08a5f", name: "Claude Code", svg: fill('<path fill-rule="evenodd" d="M2.75 4H21.250V10.500H23V13.750H21.250V15.250H20V20H18.400V15.250H17.400V20H15.800V15.250H8.200V20H6.600V15.250H5.600V20H4V15.250H2.750V13.750H1V10.500H2.750ZM6.5 7.25V10.750H8V7.250ZM16 7.25V10.750H17.500V7.250Z"/>') },
    codex: { color: "#7db4fa", name: "Codex", svg: stroke('<path d="M13.43 5.24A3.28 3.28 0 0 1 18.41 9.02 3.28 3.28 0 0 1 18.56 15.26 3.28 3.28 0 0 1 13.77 19.28 3.28 3.28 0 0 1 7.65 18.04 3.28 3.28 0 0 1 4.8 12.48 3.28 3.28 0 0 1 7.37 6.78 3.28 3.28 0 0 1 13.43 5.24Z"/><path d="m8.8 9.6 2.3 2.3-2.3 2.3M12.9 14.4h2.6"/>', 'stroke-width="2"') },
    agy: { color: "#5fe0b8", name: "Antigravity", svg: fill('<path d="M2.2 19.2C4.5 16.5 6.8 11 8.6 6.8 9.4 4.9 10.6 3.6 12 3.6S14.6 4.9 15.4 6.8C17.2 11 19.5 16.5 21.8 19.2 22.4 19.9 22 20.6 21.1 20.5 19.6 20.3 18.3 19.4 17.4 18 15.9 15.6 14.3 12.4 12 12.4S8.1 15.6 6.6 18C5.7 19.4 4.4 20.3 2.9 20.5 2 20.6 1.6 19.9 2.2 19.2Z"/>') },
    opencode: { color: "#d9b450", name: "OpenCode", svg: fill('<path fill-rule="evenodd" d="M5.5 3H18.500C19.9 3 21 4.1 21 5.5V18.500C21 19.9 19.9 21 18.5 21H5.500C4.1 21 3 19.9 3 18.5V5.500C3 4.1 4.1 3 5.5 3ZM5.6 5.6V18.400H18.400V5.600Z"/><path d="M9 9H15V15H9Z"/>') },
    shell: { color: "#a4adbd", name: "셸", svg: stroke('<path d="m6 8 4.5 4L6 16M12.5 16.5H18"/>', 'stroke-width="2.1"') },
  };

  window.Icons = I;
  window.AgentGlyphs = A;
})();
