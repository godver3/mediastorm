// Admin command palette: one search box over every admin page (from the sidebar)
// and every setting (from the settings schema). Opened from the top-bar Search
// button, Ctrl/Cmd+K, or "/" outside a text field.
(function () {
    'use strict';

    const trigger = document.querySelector('[data-command-palette-open]');
    if (!trigger) return;
    const basePath = trigger.dataset.basePath || '';
    const contentSearch = trigger.hasAttribute('data-content-search');
    const MAX_RESULTS = 40;

    let dialog = null;
    let input = null;
    let list = null;
    let entries = null;
    let schemaLoaded = false;
    let results = [];
    let activeIndex = 0;

    function normalize(text) {
        return String(text || '').toLowerCase().replace(/\s+/g, ' ').trim();
    }

    function pageEntries() {
        const seen = new Set();
        const out = [];
        document.querySelectorAll('#navMenu a.sidebar-nav-link').forEach(link => {
            const label = (link.querySelector('span') || link).textContent.trim();
            const href = link.getAttribute('href');
            if (!label || !href || seen.has(href)) return;
            seen.add(href);
            const group = link.closest('details')?.querySelector('summary .sidebar-group-summary-main span')?.textContent.trim() || '';
            out.push({ kind: 'Page', label, context: group, href, haystack: normalize(label + ' ' + group) });
        });
        if (contentSearch) out.push({ kind: 'Page', label: 'Content search', context: 'Search', href: basePath + '/search', haystack: 'content search find movie show title' });
        return out;
    }

    function collectFields(sectionKey, sectionLabel, fields, prefix, out) {
        Object.entries(fields || {}).forEach(([key, field]) => {
            if (!field || typeof field !== 'object') return;
            const label = field.label || key;
            out.push({
                kind: 'Setting',
                label,
                context: 'Settings › ' + sectionLabel,
                href: basePath + '/settings#' + sectionKey + '.' + prefix + key,
                haystack: normalize([label, sectionLabel, prefix + key, field.description].join(' ')),
            });
            if (field.fields) collectFields(sectionKey, sectionLabel, field.fields, prefix + key + '.', out);
        });
    }

    async function loadSchema() {
        if (schemaLoaded) return;
        schemaLoaded = true;
        try {
            const response = await fetch(basePath + '/api/schema', { credentials: 'same-origin' });
            if (!response.ok) return;
            const schema = await response.json();
            const out = [];
            Object.entries(schema || {}).forEach(([sectionKey, section]) => {
                if (!section || typeof section !== 'object') return;
                const sectionLabel = section.label || sectionKey;
                out.push({
                    kind: 'Settings',
                    label: sectionLabel,
                    context: 'Settings section',
                    href: basePath + '/settings#' + sectionKey,
                    haystack: normalize(sectionLabel + ' ' + sectionKey + ' ' + (section.description || '')),
                });
                collectFields(sectionKey, sectionLabel, section.fields, '', out);
            });
            entries = entries.concat(out);
            if (dialog && !dialog.hidden) render();
        } catch (_) {
            schemaLoaded = false;
        }
    }

    function score(entry, terms, query) {
        const label = normalize(entry.label);
        let total = 0;
        for (const term of terms) {
            const idx = entry.haystack.indexOf(term);
            if (idx < 0) return -1;
            total += label.includes(term) ? 10 : 1;
        }
        if (label === query) total += 50;
        else if (label.startsWith(query)) total += 25;
        if (entry.kind === 'Page') total += 6;
        else if (entry.kind === 'Settings') total += 3;
        return total;
    }

    function search(query) {
        const q = normalize(query);
        if (!q) return entries.filter(entry => entry.kind === 'Page').slice(0, MAX_RESULTS);
        const terms = q.split(' ');
        return entries
            .map(entry => ({ entry, s: score(entry, terms, q) }))
            .filter(item => item.s >= 0)
            .sort((a, b) => b.s - a.s || a.entry.label.localeCompare(b.entry.label))
            .slice(0, MAX_RESULTS)
            .map(item => item.entry);
    }

    function escapeHtml(text) {
        return String(text).replace(/[&<>"']/g, ch => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[ch]);
    }

    function render() {
        const query = input.value;
        results = search(query);
        if (contentSearch && query.trim()) {
            results.push({ kind: 'Content', label: 'Search titles for “' + query.trim() + '”', context: 'Content search', href: basePath + '/search?q=' + encodeURIComponent(query.trim()) });
        }
        activeIndex = Math.min(activeIndex, Math.max(results.length - 1, 0));
        if (!results.length) {
            list.innerHTML = '<li class="cmdk-empty">No matches</li>';
            return;
        }
        list.innerHTML = results.map((entry, index) =>
            '<li role="option" id="cmdk-opt-' + index + '" class="cmdk-item' + (index === activeIndex ? ' active' : '') + '" aria-selected="' + (index === activeIndex) + '" data-index="' + index + '">' +
            '<span class="cmdk-kind">' + escapeHtml(entry.kind) + '</span>' +
            '<span class="cmdk-text"><span class="cmdk-label">' + escapeHtml(entry.label) + '</span>' +
            (entry.context ? '<span class="cmdk-context">' + escapeHtml(entry.context) + '</span>' : '') + '</span></li>'
        ).join('');
        input.setAttribute('aria-activedescendant', 'cmdk-opt-' + activeIndex);
        list.querySelector('.active')?.scrollIntoView({ block: 'nearest' });
    }

    function go(entry) {
        if (!entry) return;
        close();
        const target = new URL(entry.href, window.location.href);
        const here = new URL(window.location.href);
        if (target.pathname === here.pathname && target.search === here.search && target.hash) {
            window.location.hash = target.hash; // same page: let hashchange handlers scroll
        } else {
            window.location.href = target.href;
        }
    }

    function build() {
        dialog = document.createElement('div');
        dialog.className = 'cmdk-backdrop';
        dialog.hidden = true;
        dialog.innerHTML =
            '<div class="cmdk" role="dialog" aria-modal="true" aria-label="Search admin">' +
            '<input class="cmdk-input" type="search" placeholder="Search pages and settings…" autocomplete="off" spellcheck="false" role="combobox" aria-expanded="true" aria-controls="cmdkList" data-1p-ignore="true" data-lpignore="true">' +
            '<ul class="cmdk-list" id="cmdkList" role="listbox"></ul>' +
            '<div class="cmdk-hint"><span>↑↓ navigate</span><span>↵ open</span><span>esc close</span></div>' +
            '</div>';
        document.body.appendChild(dialog);
        input = dialog.querySelector('.cmdk-input');
        list = dialog.querySelector('.cmdk-list');

        dialog.addEventListener('mousedown', event => { if (event.target === dialog) close(); });
        input.addEventListener('input', () => { activeIndex = 0; render(); });
        input.addEventListener('keydown', event => {
            if (event.key === 'ArrowDown') { activeIndex = Math.min(activeIndex + 1, results.length - 1); render(); event.preventDefault(); }
            else if (event.key === 'ArrowUp') { activeIndex = Math.max(activeIndex - 1, 0); render(); event.preventDefault(); }
            else if (event.key === 'Enter') { go(results[activeIndex]); event.preventDefault(); }
            else if (event.key === 'Escape') { close(); event.preventDefault(); }
        });
        list.addEventListener('click', event => {
            const item = event.target.closest('[data-index]');
            if (item) go(results[Number(item.dataset.index)]);
        });
    }

    function open() {
        if (!dialog) build();
        if (!entries) entries = pageEntries();
        loadSchema();
        dialog.hidden = false;
        input.value = '';
        activeIndex = 0;
        render();
        input.focus();
    }

    function close() {
        if (!dialog || dialog.hidden) return;
        dialog.hidden = true;
        trigger.focus();
    }

    trigger.addEventListener('click', event => { event.preventDefault(); open(); });
    document.addEventListener('keydown', event => {
        if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
            event.preventDefault();
            dialog && !dialog.hidden ? close() : open();
            return;
        }
        if (event.key === '/' && !event.metaKey && !event.ctrlKey && !event.altKey) {
            const el = document.activeElement;
            const typing = el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName));
            if (!typing && (!dialog || dialog.hidden)) { event.preventDefault(); open(); }
        }
    });
})();
