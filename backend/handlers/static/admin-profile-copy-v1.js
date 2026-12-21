// Copying people on the Households & people page: "Start from" in Add Person
// and "Copy settings from…". Uses the globals of accounts.html.
const PROFILE_COPY_SECTIONS = [
  ['playback', 'Playback, audio and subtitles'],
  ['quality', 'Quality and filtering'],
  ['home', 'Home shelves'],
  ['display', 'Display and app preferences'],
  ['live', 'Live TV, sports and calendar'],
];

// Admins see every household, where names repeat, so theirs name the household.
function profileCopyOptions(selectedId = '', excludeId = '') {
  return accounts
    .flatMap(account => profiles
      .filter(profile => profile.accountId === account.id && profile.id !== excludeId)
      .map(profile => {
        const label = isAdmin ? `${account.username} › ${profile.name}` : profile.name;
        return `<option value="${escapeHtml(profile.id)}" ${profile.id === selectedId ? 'selected' : ''}>${escapeHtml(label)}</option>`;
      }))
    .join('');
}

function startFromField(selectedId) {
  if (!profiles.length) return '';
  return `<div class="form-group">
    <label class="form-label" for="profileStartFrom">Start from</label>
    <select id="profileStartFrom" name="copyFrom" class="form-select" onchange="onStartFromChange(this.form)">
      <option value="">Blank</option>${profileCopyOptions(selectedId)}
    </select>
  </div>`;
}

function startFromDetails() {
  return `<div class="form-group" id="profileCopyDetails" hidden>
    <p class="form-hint" id="profileCopySummary"></p>
    <label style="display:flex;align-items:flex-start;gap:0.5rem;cursor:pointer;margin:0.75rem 0;">
      <input type="checkbox" name="copyWatchData" style="margin-top:0.2rem;">
      <span>Also copy watch history, progress, watchlist, custom lists and hidden titles</span>
    </label>
    <p class="form-hint">Not copied: PIN, devices, stream limit, automations, notifications, recordings and linked accounts such as Trakt or Plex. Library and Live TV access comes from the household. Home shelves for custom lists are only kept if you copy the lists too. Later changes don't carry over.</p>
  </div>`;
}

function onStartFromChange(form) {
  if (!form.copyFrom) return;
  const source = profiles.find(profile => profile.id === form.copyFrom.value);
  const details = document.getElementById('profileCopyDetails');
  details.hidden = !source;
  // Only replace a name that came from an earlier choice, never a typed one.
  if (!form.name.value.trim() || form.name.value === form.dataset.copiedName) {
    form.name.value = source ? source.name : '';
    form.dataset.copiedName = form.name.value;
  }
  if (source) {
    document.getElementById('profileCopySummary').textContent =
      `Copies ${source.name}'s settings, home shelves${source.hasIcon ? ', icon' : ''}${source.isKidsProfile ? ' and kids restrictions' : ' and color'}.`;
    form.querySelectorAll('input[name="color"]').forEach(input => {
      input.checked = input.value.toLowerCase() === (source.color || '').toLowerCase();
      input.nextElementSibling.style.borderColor = input.checked ? 'white' : 'transparent';
    });
  } else {
    form.copyWatchData.checked = false;
    if (!form.querySelector('input[name="color"]:checked')) {
      const first = form.querySelector('input[name="color"]');
      first.checked = true;
      first.nextElementSibling.style.borderColor = 'white';
    }
  }
  // A kids profile stays one when copied; its restrictions can be edited later.
  const wasLocked = form.isKids.disabled;
  form.isKids.disabled = Boolean(source?.isKidsProfile);
  if (form.isKids.disabled) form.isKids.checked = true;
  else if (wasLocked) form.isKids.checked = false;
  updateCopyWatchData(form);
}

// An adult's history can't go to a kids profile.
function updateCopyWatchData(form) {
  if (!form.copyWatchData) return;
  const source = profiles.find(profile => profile.id === form.copyFrom.value);
  const blocked = Boolean(source && !source.isKidsProfile && form.isKids.checked);
  form.copyWatchData.disabled = blocked;
  if (blocked) form.copyWatchData.checked = false;
  form.copyWatchData.closest('label').title = blocked ? "An adult's history can't be copied to a kids profile" : '';
}

// The part of the create request that depends on "Start from".
function startFromRequest(form) {
  if (!form.copyFrom?.value) return {};
  return {
    copyFrom: form.copyFrom.value,
    copyWatchData: form.copyWatchData.checked,
    color: form.querySelector('input[name="color"]:checked')?.value || '',
  };
}

async function showCreatedProfile(created, copyFrom) {
  expandedHouseholds.add(created.accountId);
  await loadData();
  const row = document.querySelector(`[data-profile-id="${CSS.escape(created.id)}"]`);
  if (row) {
    row.scrollIntoView({ block: 'center' });
    row.animate([{ background: 'var(--bg-hover, var(--bg-tertiary))' }, { background: 'transparent' }], { duration: 2500 });
  }
  if (created.copyWarnings?.length) {
    showToast(`Person created, but these could not be copied: ${escapeHtml(created.copyWarnings.join(', '))}`, 'error');
  }
  if (profiles.find(profile => profile.id === copyFrom)?.hasPin) {
    showToast('The copy has no PIN. Set one under Edit, Restrictions.', 'info');
  }
}

function showCopySettingsModal(profileId) {
  const target = profiles.find(profile => profile.id === profileId);
  if (!target) return;
  const checks = PROFILE_COPY_SECTIONS.map(([id, label]) =>
    `<label style="display:flex;align-items:center;gap:0.5rem;cursor:pointer;padding:0.25rem 0;"><input type="checkbox" name="section" value="${id}" checked> ${label}</label>`
  ).join('');
  showModal(`
    <div class="card-header"><h2>Copy settings to ${escapeHtml(target.name)}</h2></div>
    <div class="card-body">
      <form onsubmit="copyProfileSettings(event, ${jsArg(profileId)})">
        <div class="form-group">
          <label class="form-label" for="copySettingsFrom">Copy from</label>
          <select id="copySettingsFrom" name="copyFrom" class="form-select" required>
            <option value="">Choose a person…</option>${profileCopyOptions('', profileId)}
          </select>
        </div>
        <div class="form-group">${checks}</div>
        <p class="form-hint">Replaces ${escapeHtml(target.name)}'s current settings in these sections. Watch history, PIN, kids restrictions, stream limit and Live TV access don't change. Home shelves for the other person's custom lists are left out.</p>
        <p class="form-hint" id="copySettingsDevices" hidden></p>
        <div style="display:flex;gap:0.5rem;justify-content:flex-end;margin-top:1.5rem;">
          <button type="button" class="btn btn-secondary" onclick="hideModal()">Cancel</button>
          <button type="submit" class="btn btn-primary">Replace settings</button>
        </div>
      </form>
    </div>`);
  const note = document.getElementById('copySettingsDevices');
  fetch(`${basePath}/api/profiles/copy-settings?profileId=${encodeURIComponent(profileId)}`)
    .then(response => (response.ok ? response.json() : null))
    .then(info => {
      if (!info?.deviceOverrides) return;
      note.textContent = `${info.deviceOverrides === 1 ? '1 device has its' : `${info.deviceOverrides} devices have their`} own overrides, which stay and still win over the copied settings.`;
      note.hidden = false;
    })
    .catch(() => {});
}

async function copyProfileSettings(event, profileId) {
  event.preventDefault();
  const form = event.target;
  const sections = [...form.querySelectorAll('input[name="section"]:checked')].map(input => input.value);
  if (!sections.length) {
    showToast('Choose at least one section to copy', 'error');
    return;
  }
  const button = form.querySelector('button[type="submit"]');
  button.disabled = true;
  try {
    const response = await fetch(`${basePath}/api/profiles/copy-settings`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profileId, copyFrom: form.copyFrom.value, sections }),
    });
    if (!response.ok) throw new Error(await response.text());
    const { undoToken } = await response.json();
    hideModal();
    showCopyUndoToast(profileId, undoToken);
  } catch (error) {
    button.disabled = false;
    showToast('Error: ' + escapeHtml(error.message), 'error');
  }
}

function showCopyUndoToast(profileId, undoToken) {
  const toast = document.createElement('div');
  toast.className = 'toast success';
  toast.setAttribute('role', 'status');
  const text = document.createElement('span');
  text.textContent = 'Settings copied';
  const undo = document.createElement('button');
  undo.type = 'button';
  undo.className = 'btn btn-secondary btn-sm';
  undo.textContent = 'Undo';
  undo.onclick = async () => {
    undo.disabled = true;
    try {
      const response = await fetch(`${basePath}/api/profiles/copy-settings/undo`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ profileId, undoToken }),
      });
      if (!response.ok) throw new Error(await response.text());
      showToast('Previous settings restored');
    } catch (error) {
      showToast('Error: ' + escapeHtml(error.message), 'error');
    }
    toast.remove();
  };
  toast.append(text, undo);
  document.getElementById('toastContainer').appendChild(toast);
  setTimeout(() => toast.remove(), 15000);
}
