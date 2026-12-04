/*
 * Theme switching for the server-rendered admin and account pages. Load it in
 * <head> (not deferred) so the stored theme is applied before first paint. The
 * same localStorage key is read by the /watch web client, so a choice made in
 * either place applies to both. Theme definitions live in themes.css.
 */
(function () {
  var KEY = 'mediastorm.theme';
  var THEMES = [
    { id: 'midnight', label: 'Midnight' },
    { id: 'indigo', label: 'Indigo' },
    { id: 'oled', label: 'OLED Black' },
    { id: 'slate', label: 'Slate' },
    { id: 'ember', label: 'Ember' },
    { id: 'mist', label: 'Mist (soft light)' },
    { id: 'light', label: 'Light' },
  ];
  var ids = THEMES.map(function (t) { return t.id; });

  function read() {
    try {
      var v = localStorage.getItem(KEY);
      return ids.indexOf(v) >= 0 ? v : 'midnight';
    } catch (e) {
      return 'midnight';
    }
  }

  function apply(id) {
    if (ids.indexOf(id) < 0) id = 'midnight';
    document.documentElement.setAttribute('data-theme', id);
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) {
      var bg = getComputedStyle(document.documentElement).getPropertyValue('--bg').trim();
      if (bg) meta.setAttribute('content', bg);
    }
  }

  function syncPickers(id) {
    document.querySelectorAll('select[data-theme-picker]').forEach(function (s) { s.value = id; });
  }

  function set(id) {
    try { localStorage.setItem(KEY, id); } catch (e) {}
    apply(id);
    syncPickers(read());
  }

  // Fill every <select data-theme-picker> on the page.
  function bindPickers() {
    var current = read();
    document.querySelectorAll('select[data-theme-picker]').forEach(function (sel) {
      if (sel.options.length === 0) {
        THEMES.forEach(function (t) {
          var o = document.createElement('option');
          o.value = t.id;
          o.textContent = t.label;
          sel.appendChild(o);
        });
      }
      sel.value = current;
      sel.addEventListener('change', function () { set(sel.value); });
    });
  }

  apply(read());
  window.mediastormTheme = { themes: THEMES, get: read, set: set };
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', function () { apply(read()); bindPickers(); });
  } else {
    bindPickers();
  }
  // Another tab (or the /watch client) changed the theme. Only apply it, never
  // write back: a tab with an older theme list would otherwise reset a theme it
  // doesn't know to midnight for every tab.
  window.addEventListener('storage', function (e) {
    if (e.key === KEY) { apply(read()); syncPickers(read()); }
  });
})();
