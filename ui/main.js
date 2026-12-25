const $ = (selector) => document.querySelector(selector);
// Row menus (⋯) stay open across refreshes until a click elsewhere closes them.
const openMenus = new Set();
document.addEventListener("click", () => {
  openMenus.clear();
  document.querySelectorAll(".mapping-menu").forEach((menu) => { menu.hidden = true; });
});
const call = (method, ...args) => mygo.call(`Service.${method}`, ...args);
const el = (tag, className, textContent = "") => Object.assign(document.createElement(tag), { className, textContent });

const accountName = (account) => [account.alias, `${account.username} @ ${account.server}`].filter(Boolean).join(" · ");

const accountForm = $("#account-form");
let editing;
// A new account asks for a user name and app password only on request. Hidden fields are disabled, so "required" ignores them.
function showPasswordFields(show) {
  for (const name of ["username", "password"]) {
    const field = accountForm.elements[name];
    field.disabled = !show;
    field.closest("label").hidden = !show;
  }
  $("#account-submit").hidden = !show;
  $("#use-password").hidden = show;
  $("#account-signin").classList.toggle("secondary", show);
}
showPasswordFields(false);
$("#use-password").onclick = () => {
  showPasswordFields(true);
  accountForm.elements.username.focus();
};

let signingIn = false;
let signInCanceled = false;
function showSigningIn(on) {
  signingIn = on;
  for (const button of [$("#account-signin"), $("#account-submit")]) {
    button.disabled = on;
    button.title = on ? "Waiting for the browser sign-in to finish" : "";
  }
  $("#signin-message").textContent = on ? "Waiting for you to approve in the browser…" : "";
  $("#signin-cancel").hidden = !on;
}
const accountDialog = $("#account-dialog");
// The page behind the dialog cannot be read, so an error shows in the dialog while it is open.
function accountError(error) {
  if (accountDialog.open) $("#account-error").textContent = String(error.message ?? error);
  else showError(error);
}
async function cancelSignIn() {
  if (!signingIn) return;
  signInCanceled = true;
  try { await call("SignInCancel"); }
  catch (error) { accountError(error); }
}
async function signIn() {
  const { server, alias } = accountForm.elements;
  if (signingIn || !server.reportValidity() || !alias.reportValidity()) return;
  signInCanceled = false;
  setStatus();
  $("#account-error").textContent = "";
  showSigningIn(true);
  $("#signin-cancel").focus();
  try {
    await call("SignIn", editing?.id ?? "", server.value, alias.value);
    showSigningIn(false);
    accountDialog.close();
    setStatus("Account saved.");
    await refresh();
  } catch (error) {
    showSigningIn(false);
    // Only the message reaches JS; this prefix (client/login_flow.go) marks a password to revoke, which must stay visible.
    if (signInCanceled && !String(error.message ?? error).includes("the server issued an app password that was not saved")) setStatus("Sign-in canceled.");
    else accountError(error);
    $("#account-signin").focus();
  }
}
$("#account-signin").onclick = signIn;
$("#signin-cancel").onclick = cancelSignIn;

// Without an account, the form adds one. folders is how many sync folders the account has.
function editAccount(account, folders) {
  editing = account;
  $("#account-title").textContent = account ? "Edit account" : "Add account";
  $("#account-error").textContent = "";
  accountForm.reset();
  showPasswordFields(Boolean(account));
  accountForm.elements.password.required = !account;
  accountForm.elements.password.placeholder = account ? "Leave blank to keep password" : "App password";
  $("#account-submit").textContent = account ? "Save changes" : "Add account";
  $("#remove-account-edit").hidden = !account;
  $("#remove-account-edit").onclick = () => confirmRemoveAccount(account, folders);
  accountDialog.showModal();
  if (account) {
    accountForm.elements.server.value = account.server;
    accountForm.elements.username.value = account.username;
    accountForm.elements.alias.value = account.alias;
    accountForm.elements.alias.focus();
  }
}
$("#add-account").onclick = () => editAccount();
$("#cancel-edit").onclick = () => accountDialog.close();
accountDialog.addEventListener("close", () => {
  cancelSignIn();
  editing = undefined;
});

let refreshID = 0;
const mappingForm = $("#mapping-form");
let editingMapping;
// A running removal cannot be canceled, so its dialog stays open until it ends.
function holdDialog(dialog, cancel, busy) {
  cancel.disabled = busy;
  cancel.title = busy ? "Waiting for the removal to finish" : "";
  dialog.oncancel = busy ? (event) => event.preventDefault() : null;
  // Chromium closes on a second Escape even when "cancel" is prevented, so stop the key itself.
  document.onkeydown = busy ? (event) => { if (event.key === "Escape") event.preventDefault(); } : null;
}
// Removal always asks first. Server files stay; the local folder goes to the trash only if chosen.
function confirmRemoveMapping(mapping) {
  const dialog = $("#remove-mapping");
  const confirm = $("#confirm-remove-mapping");
  $("#remove-mapping-question").textContent = "Remove sync folder " + mapping.local + "?";
  $("#remove-mapping-error").textContent = "";
  $("#keep-mapping").onclick = () => dialog.close();
  dialog.querySelector('[value="keep"]').checked = true;
  confirm.onclick = async () => {
    setStatus();
    confirm.disabled = true;
    confirm.textContent = "Removing…";
    holdDialog(dialog, $("#keep-mapping"), true);
    const trashLocal = dialog.querySelector('[name="mapping-local"]:checked').value === "trash";
    try {
      await call("RemoveMapping", mapping.id, trashLocal);
      dialog.close();
      mappingDialog.close();
      setStatus("Sync folder removed.");
    } catch (error) {
      $("#remove-mapping-error").textContent = String(error);
    } finally {
      confirm.disabled = false;
      confirm.textContent = "Remove sync folder";
      holdDialog(dialog, $("#keep-mapping"), false);
      await refresh();
    }
  };
  dialog.showModal();
}

// Theme: system by default; chosen in Settings > Appearance.
const themeSelect = $("#theme-select");
const themeOrder = ["system", "light", "dark"];
let themeName = "system";
try { themeName = themeOrder.includes(localStorage.getItem("theme")) ? localStorage.getItem("theme") : "system"; } catch {}
function applyTheme(name) {
  if (name === "system") delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = name;
  themeSelect.value = name;
}
themeSelect.onchange = () => {
  themeName = themeSelect.value;
  try { localStorage.setItem("theme", themeName); } catch {}
  applyTheme(themeName);
};
applyTheme(themeName);

// Palette: mint by default; works with both light and dark themes.
const paletteSelect = $("#palette-select");
function applyPalette(name) {
  document.documentElement.dataset.palette = name;
  paletteSelect.value = name;
}
paletteSelect.onchange = () => {
  try { localStorage.setItem("palette", paletteSelect.value); } catch {}
  applyPalette(paletteSelect.value);
};
let savedPalette = null;
try { savedPalette = localStorage.getItem("palette"); } catch {}
applyPalette(savedPalette === "kalium" ? "kalium" : "mint");

// #status sits under the tabs, so these messages show on every tab.
function setStatus(text = "", isError = false) {
  $("#status").classList.toggle("status-error", isError);
  $("#status").textContent = text;
}
// The "Error:" word marks an error for people who cannot tell the color.
function showError(error) { setStatus("Error: " + (error.message ?? error), true); }

// Tabs: Activity, Search, Settings, Conflicts, About. Only one panel is shown at a time.
function showTab(name) {
  setStatus();
  for (const tab of document.querySelectorAll(".tab")) {
    const on = tab.dataset.tab === name;
    tab.setAttribute("aria-selected", String(on));
    $("#panel-" + tab.dataset.tab).hidden = !on;
  }
  if (name === "about") showServerVersions();
  if (name === "settings") loadStartAtLogin();
}
document.querySelectorAll(".tab").forEach((tab) => { tab.onclick = () => showTab(tab.dataset.tab); });
showTab("activity");

// Asked each time the About tab opens. Only the newest request may write.
let versionRequest = 0;
async function showServerVersions() {
  const request = ++versionRequest;
  const box = $("#server-versions");
  try {
    const accounts = await call("Accounts");
    if (request !== versionRequest) return;
    if (!accounts.length) return box.replaceChildren(el("p", "empty", "No accounts yet. Add one in Settings."));
    const cells = new Map(accounts.map((account) => [account.id, el("dd", "", "Checking…")]));
    const list = el("dl", "conflict-help");
    list.append(...accounts.flatMap((account) => [el("dt", "", accountName(account)), cells.get(account.id)]));
    box.replaceChildren(list);
    const versions = await call("ServerVersions").catch((error) => accounts.map(({ id }) => ({ accountId: id, error: error.message ?? String(error) })));
    if (request !== versionRequest) return;
    for (const { accountId, version, error } of versions) {
      const cell = cells.get(accountId);
      if (!cell) continue; // added while the servers were asked
      cell.textContent = error || version;
      cell.classList.toggle("has-error", Boolean(error));
    }
  } catch (error) {
    if (request === versionRequest) box.replaceChildren(el("p", "load-error", "Error: " + (error.message ?? error)));
  }
}

function confirmRemoveAccount(account, folders) {
  const dialog = $("#remove-account");
  const confirm = $("#confirm-remove");
  $("#remove-question").textContent = "Remove " + accountName(account) + " and its sync folders?";
  $("#remove-account-local-legend").textContent = `Local folders (${folders})`;
  $("#remove-error").textContent = "";
  $("#keep-account").onclick = () => dialog.close();
  dialog.querySelector('[name="account-local"][value="keep"]').checked = true;
  confirm.onclick = async () => {
    setStatus();
    confirm.disabled = true;
    confirm.textContent = "Removing…";
    holdDialog(dialog, $("#keep-account"), true);
    const trashLocal = dialog.querySelector('[name="account-local"]:checked').value === "trash";
    try {
      await call("RemoveAccount", account.id, trashLocal);
      dialog.close();
      accountDialog.close();
      setStatus("Account removed.");
    } catch (error) {
      $("#remove-error").textContent = String(error);
    } finally {
      confirm.disabled = false;
      confirm.textContent = "Remove account";
      holdDialog(dialog, $("#keep-account"), false);
      await refresh();
    }
  };
  dialog.showModal();
}

const mappingDialog = $("#mapping-dialog");
// Without a mapping, the form adds one to the account with accountID.
function editMapping(mapping, accountID) {
  editingMapping = mapping;
  $("#mapping-title").textContent = mapping ? "Edit sync folder" : "Add sync folder";
  mappingForm.reset();
  mappingForm.elements.account.value = mapping?.accountId ?? accountID;
  $("#mapping-error").textContent = "";
  $("#mapping-note").hidden = $("#remove-mapping-edit").hidden = !mapping;
  $("#remove-mapping-edit").onclick = () => confirmRemoveMapping(mapping);
  $("#mapping-submit").textContent = mapping ? "Save changes" : "Add sync folder";
  if (mapping) {
    const path = new URL(mapping.remote).pathname.replace(/^.*?\/remote\.php\/dav\/files\/[^/]+\/?/, "");
    mappingForm.elements.remotePath.value = decodeURIComponent(path) || ".";
    mappingForm.elements.local.value = mapping.local;
  }
  mappingDialog.showModal();
  mappingForm.elements.remotePath.focus();
}
$("#cancel-mapping").onclick = () => mappingDialog.close();
mappingDialog.addEventListener("close", () => { editingMapping = undefined; });

$("#global-rules").onclick = () => editRules();
async function editRules(mapping) {
  const dialog = $("#rules-dialog");
  const input = $("#rules");
  const save = $("#rules-save");
  const error = $("#rules-error");
  $("#rules-title").textContent = mapping ? "Folder exclusions" : "Global exclusions";
  $("#rules-scope").textContent = mapping
    ? "These rules apply after global rules for " + mapping.local
    : "Applies to all sync folders. Starts with Nextcloud’s default patterns.";
  $("#inherited").hidden = !mapping;
  error.textContent = "";
  setStatus();
  try {
    const global = await call("GlobalExclusions");
    $("#inherited pre").textContent = global || "No global rules.";
    input.value = mapping ? mapping.exclusions.join("\n") : global;
    dialog.showModal();
  } catch (err) {
    showError(err);
    return;
  }
  $("#rules-cancel").onclick = () => dialog.close();
  save.onclick = async () => {
    save.disabled = true;
    try {
      await call("SaveExclusions", mapping?.id ?? "", input.value);
      dialog.close();
      setStatus("Exclusions saved. Changes apply on the next sync.");
      await refresh();
    } catch (err) {
      if (dialog.open) error.textContent = String(err);
      else showError(err);
    } finally { save.disabled = false; }
  };
}

const missingDialog = $("#missing-dialog");
function reviewMissing(mapping) {
  $("#missing-paths").textContent = mapping.remoteLabel + "\n" + mapping.local;
  $("#missing-error").textContent = "";
  function confirmRemoval(confirm) {
    for (const id of ["download", "ignore", "remove"]) $("#missing-" + id).hidden = confirm;
    for (const id of ["warning", "back", "confirm"]) $("#missing-" + id).hidden = !confirm;
    if (confirm) $("#missing-back").focus();
  }
  async function resolve(action) {
    try {
      await call("ResolveMissing", mapping.id, action);
      missingDialog.close();
      await refresh();
    } catch (error) { $("#missing-error").textContent = String(error); }
  }
  confirmRemoval(false);
  $("#missing-remove").onclick = () => confirmRemoval(true);
  $("#missing-back").onclick = () => confirmRemoval(false);
  $("#missing-download").onclick = () => resolve("download");
  $("#missing-ignore").onclick = () => resolve("ignore");
  $("#missing-confirm").onclick = () => resolve("remove");
  missingDialog.showModal();
}

// The red dot on a tab says that something there waits for the user.
function markTab(name, count) {
  const tab = $(`.tab[data-tab="${name}"]`);
  tab.querySelector(".tab-dot").hidden = !count;
  tab.querySelector(".visually-hidden").textContent = count ? `${count} item${count === 1 ? " needs" : "s need"} attention` : "";
}

async function refresh() {
  const request = ++refreshID;
  const [accounts, mappings, conflicts, queue] = await Promise.all([
    call("Accounts"), call("Mappings"), call("Conflicts"), call("Queue"),
  ]);
  // Choices no sync has applied yet, by mapping ID and path.
  const queued = new Map(await Promise.all([...new Set(conflicts.map((c) => c.mappingId))].map(
    async (id) => [id, await call("PendingResolutions", id)])));
  if (request !== refreshID) return;
  // Conflicts with two versions and no queued choice yet: these wait for the user.
  const undecided = conflicts.filter((c) => !c.reason.startsWith("not synced: ") && !Object.hasOwn(queued.get(c.mappingId), c.path));
  $("#parallel").checked = queue.parallel;
  $("#cpu-level").value = queue.cpuLevel;
  if (editing && !accounts.some(a => a.id === editing.id)) accountDialog.close();
  if (editingMapping && !mappings.some(m => m.id === editingMapping.id)) mappingDialog.close();
  const select = $("#account-select");
  const selected = select.value;
  select.replaceChildren(...accounts.map((account) => {
    const option = document.createElement("option");
    option.value = account.id;
    option.textContent = accountName(account);
    return option;
  }));
  if (accounts.some(a => a.id === selected)) select.value = selected;
  for (const control of [$("#search-term"), $("#search-submit")]) {
    control.disabled = !accounts.length;
    control.title = accounts.length ? "" : "Add an account in Settings first";
  }
  const accountHeading = (account, folders) => {
    const row = el("div", "account-heading");
    const name = el("h4", "", accountName(account));
    const actions = document.createElement("div");
    const edit = document.createElement("button");
    edit.className = "secondary";
    edit.textContent = "Edit account";
    edit.setAttribute("aria-label", "Edit account " + name.textContent);
    edit.onclick = () => editAccount(account, folders);
    const add = el("button", "secondary", "Add sync folder");
    add.setAttribute("aria-label", "Add sync folder to " + name.textContent);
    add.onclick = () => editMapping(undefined, account.id);
    actions.append(add, edit);
    row.append(name, actions);
    return row;
  };
  // Keep earlier search results: only the note is replaced.
  if (!$("#search-results > div")) $("#search-results").replaceChildren(el("p", "empty", accounts.length
    ? "No search yet. Type part of a name and press Search."
    : "Search needs an account. Add one in Settings."));
  const rank = mapping => {
    const state = queue.jobs[mapping.id]?.state;
    if (state === "running" || state === "stopping") return -1;
    return state === "waiting" ? queue.waiting.indexOf(mapping.id) : Infinity;
  };
  mappings.sort((a, b) => rank(a) - rank(b));
  const list = $("#mapping-list");
  // Live progress belongs to Sync activity only; folder rows show controls.
  // Activity rows: progress and Sync, the rest in the ⋯ menu. Settings rows: folder changes.
  const buildRow = (mapping, activity) => {
    const row = document.createElement("article");
    row.className = "mapping";
    const details = document.createElement("div");
    details.className = "mapping-details";
    const remote = document.createElement("span");
    remote.textContent = "Server: " + mapping.remoteLabel;
    remote.title = mapping.remote;
    const local = document.createElement("button");
    local.type = "button";
    local.className = "text-button local-folder";
    local.title = "Open in file manager";
    local.setAttribute("aria-label", `Open local folder ${mapping.local}`);
    local.onclick = async () => {
      setStatus();
      try { await call("OpenLocalFolder", mapping.id); }
      catch (error) { showError(error); }
    };
    local.textContent = mapping.local;
    const localLine = document.createElement("span");
    localLine.append("Local folder: ", local);
    const job = queue.jobs[mapping.id];
    const position = queue.waiting.indexOf(mapping.id);
    const busy = Number.isFinite(rank(mapping));
    // A folder with an error cannot sync, so the actions that need its history are disabled.
    const broken = mapping.error ? "Its sync history cannot be read. See the error text." : "";
    const progress = document.createElement("div");
    if (activity) progress.id = "progress-" + mapping.id;
    progress.className = "job-progress";
    renderProgress(progress, mapping.error || (mapping.paused ? "Nothing runs until you resume it from the ⋯ menu." : position >= 0
      ? `Position ${position + 1} of ${queue.waiting.length} in the queue` : job?.message || "Not synced yet"), Boolean(broken) || job?.state === "error");
    // Both lists use the same word for the same state.
    const [state, tone] = broken ? ["Error", "error"] : mapping.paused ? ["Paused"] : position >= 0 ? ["Waiting"] : busy ? ["Syncing"]
      : job?.state === "error" ? ["Error", "error"] : job?.state === "missing" ? ["Needs your decision", "warn"]
      : job?.state === "offline" ? ["Retrying", "warn"] : job?.state === "checking" ? ["Checking"]
      : job?.state === "done" && queue.planned?.[mapping.id] ? ["Changes waiting"] : [""];
    // Settings groups the rows by account, so a waiting one needs its place in the queue.
    details.append(remote, localLine, ...(activity || state === "Error" || position >= 0 ? [progress] : []));
    if (activity && queue.watchers[mapping.id]) {
      const watcher = el("span", "hint", queue.watchers[mapping.id]);
      watcher.id = "watcher-" + mapping.id;
      watcher.title = queue.planned?.[mapping.id] ? "The folder changed while it synced, so these changes may not be on the server yet."
        : "Syncs run meanwhile. Until this ends, new local changes wait for the next sync.";
      progress.before(watcher);
    }
    if (activity && undecided.some((c) => c.mappingId === mapping.id)) {
      const open = el("button", "text-button", "Open Conflicts to choose what to keep.");
      open.type = "button";
      open.onclick = () => {
        const tab = $('.tab[data-tab="messages"]');
        tab.click();
        tab.focus(); // the pressed button is hidden with its panel
      };
      details.prepend(el("span", "badge warn waiting", "Waiting for your input"), open);
    }
    if (state) details.prepend(el("span", `badge ${tone ?? ""}`, state));
    row.dataset.state = state;
    const pause = document.createElement("button");
    pause.type = "button";
    pause.className = "menu-item";
    pause.title = "Nothing runs until you resume";
    pause.textContent = mapping.paused ? "Resume" : "Pause";
    pause.setAttribute("aria-label", `${mapping.paused ? "Resume" : "Pause"} sync for ${mapping.local}`);
    pause.addEventListener("click", async () => {
      setStatus();
      try { await call("SetPaused", mapping.id, !mapping.paused); await refresh(); }
      catch (error) { showError(error); }
    });
    const exclusions = document.createElement("button");
    exclusions.type = "button";
    exclusions.className = activity ? "menu-item" : "secondary";
    exclusions.disabled = Boolean(broken);
    exclusions.title = broken || "Files and folders that never sync";
    exclusions.textContent = `Folder exclusions (${mapping.exclusions?.length ?? 0})`;
    exclusions.setAttribute("aria-label", "Edit exclusions for " + mapping.local);
    exclusions.onclick = () => editRules(mapping);
    const actions = document.createElement("div");
    actions.className = "path-picker";
    const sync = document.createElement("button");
    const missing = job?.state === "missing";
    const offline = job?.state === "offline";
    sync.textContent = missing ? "Review" : busy ? "Stop" : offline ? "Retry now" : "Sync now";
    sync.className = missing ? "sync-folder" : "sync-folder secondary"; // filled only when a decision waits
    sync.disabled = job?.state === "ignored" || job?.state === "stopping" || ((mapping.paused || Boolean(broken)) && !busy);
    sync.title = sync.disabled ? broken || (mapping.paused ? "Paused. Resume first." : job?.state === "ignored" ? "Ignored until restart" : "Stopping…") : "";
    sync.setAttribute("aria-label", `${sync.textContent} ${mapping.local}`);
    sync.onclick = () => missing ? reviewMissing(mapping) : queueAction(busy ? "StopSync" : "SyncFolder", mapping.id);
    const edit = document.createElement("button");
    edit.type = "button";
    edit.className = activity ? "menu-item" : "secondary";
    edit.textContent = "Edit";
    edit.setAttribute("aria-label", "Edit mapping for " + mapping.local);
    edit.onclick = () => editMapping(mapping);
    // Editing waits for the running sync; Stop sync lets the user change it now.
    edit.disabled = busy || Boolean(broken);
    edit.title = broken || (busy ? "Can't edit while syncing. Stop the sync first." : "");
    const chooseFolders = document.createElement("button");
    chooseFolders.type = "button";
    chooseFolders.className = activity ? "menu-item" : "secondary";
    chooseFolders.textContent = "Choose folders";
    chooseFolders.setAttribute("aria-label", "Choose folders to sync for " + mapping.local);
    chooseFolders.onclick = () => editFolderSelection(mapping);
    chooseFolders.disabled = Boolean(broken);
    chooseFolders.title = broken;
    if (activity) {
      const wrap = document.createElement("div");
      wrap.className = "mapping-more-wrap";
      const more = document.createElement("button");
      more.type = "button";
      more.className = "secondary mapping-more";
      more.textContent = "⋯";
      more.setAttribute("aria-label", "More actions for " + mapping.local);
      const menu = document.createElement("div");
      menu.className = "mapping-menu";
      menu.hidden = !openMenus.has(mapping.id);
      more.setAttribute("aria-expanded", String(!menu.hidden));
      more.onclick = (event) => {
        event.stopPropagation();
        const open = menu.hidden;
        menu.hidden = !open;
        if (open) openMenus.add(mapping.id); else openMenus.delete(mapping.id);
        more.setAttribute("aria-expanded", String(open));
      };
      const openFolder = document.createElement("button");
      openFolder.type = "button";
      openFolder.className = "menu-item";
      openFolder.textContent = "Open folder";
      openFolder.onclick = local.onclick;
      menu.append(pause, openFolder, edit, chooseFolders, exclusions);
      wrap.append(more, menu);
      actions.append(sync, wrap);
      row.append(details, actions);
      return row;
    }
    // One line of buttons: the settings first, then, on the right, what depends on the state.
    actions.className = "row-actions";
    const now = el("div", "row-now");
    actions.append(edit, chooseFolders, exclusions, now);
    if (position >= 0) {
      for (const [label, delta] of [["Up", -1], ["Down", 1]]) {
        const move = document.createElement("button");
        move.textContent = "Move " + label.toLowerCase();
        move.className = "secondary";
        move.setAttribute("aria-label", `Move ${mapping.local} ${label.toLowerCase()}`);
        move.disabled = position + delta < 0 || position + delta >= queue.waiting.length;
        move.title = move.disabled ? (delta < 0 ? "Already first in the queue" : "Already last in the queue") : "";
        move.onclick = () => queueAction("MoveSync", mapping.id, delta);
        now.append(move);
      }
    }
    if (broken) {
      // The other Remove button is in the edit form, which is disabled here.
      const remove = document.createElement("button");
      remove.type = "button";
      remove.className = "secondary danger";
      remove.textContent = "Remove";
      remove.setAttribute("aria-label", "Remove sync folder " + mapping.local);
      remove.onclick = () => confirmRemoveMapping(mapping);
      now.append(remove);
    }
    if (busy) {
      const stop = document.createElement("button");
      stop.type = "button";
      stop.className = "secondary";
      stop.textContent = "Stop"; // as in Activity
      stop.setAttribute("aria-label", "Stop sync for " + mapping.local);
      stop.onclick = () => queueAction("StopSync", mapping.id);
      now.append(stop);
    }
    row.append(details, actions);
    return row;
  };
  list.replaceChildren(...mappings.map((mapping) => buildRow(mapping, true)));
  const settingsList = $("#settings-mapping-list");
  const known = new Set(accounts.map((account) => account.id));
  settingsList.replaceChildren(...accounts.map((account) => {
    const own = mappings.filter((mapping) => mapping.accountId === account.id);
    const group = el("section", "account-group");
    const folders = el("div", "mapping-list");
    folders.append(...(own.length ? own.map((mapping) => buildRow(mapping, false))
      : [el("p", "empty", "No sync folders yet. Use “Add sync folder” above.")]));
    group.setAttribute("aria-label", accountName(account));
    group.append(accountHeading(account, own.length), folders);
    return group;
  }), ...mappings.filter((mapping) => !known.has(mapping.accountId)).map((mapping) => buildRow(mapping, false)));
  if (!mappings.length) {
    list.replaceChildren(el("p", "empty", accounts.length
      ? "No sync folders yet. Add one in Settings."
      : "No sync folders yet. Add an account in Settings first."));
  }
  if (!settingsList.children.length) settingsList.append(el("p", "empty", "No accounts yet. Use “Add account” above to connect a server, then add a sync folder."));
  const conflictList = $("#conflict-list");
  const groups = new Map();
  for (const conflict of conflicts) {
    const key = conflict.mappingId + "\u0000" + conflict.reason;
    if (!groups.has(key)) groups.set(key, { mappingId: conflict.mappingId, reason: conflict.reason, items: [] });
    groups.get(key).items.push(conflict);
  }
  const choices = [
    ["keep-local", "Keep local", "Upload the local file over the server copy. If the local file is gone, delete the server copy."],
    ["keep-remote", "Keep remote", "Move the local file to the trash and download the server copy. If the server file is gone, only the local file moves."],
    ["keep-both", "Keep both", "Keep the local file as a copy and download the server version."],
  ];
  // A refresh must not collapse an expanded list. Read the DOM: the toggle event comes too late.
  const expanded = new Set([...conflictList.querySelectorAll("details[open]")].map((d) => d.dataset.key));
  conflictList.replaceChildren(...[...groups].map(([key, group]) => {
    const item = el("li", "conflict-group");
    const owner = mappings.find((m) => m.id === group.mappingId);
    const bulk = el("div", "conflict-actions");
    // Paths that could not be synced are listed too, but there are no two versions to choose from.
    const groupChoices = group.reason.startsWith("not synced: ") ? [] : choices;
    const acknowledge = (label, paths) => {
      const button = document.createElement("button");
      button.className = "secondary";
      button.title = "Hide this message until the error changes. The next sync still tries again.";
      button.textContent = label;
      button.onclick = () => {
        button.disabled = true;
        acknowledgeProblems(group.mappingId, paths, group.reason);
      };
      return button;
    };
    if (!groupChoices.length) bulk.append(el("p", "hint", "Nothing to choose here. Fix the cause, or exclude the path. The next sync tries again."));
    // Object.hasOwn: a path such as "constructor" must not match what every object inherits.
    const pending = queued.get(group.mappingId);
    const isQueued = (conflict) => Object.hasOwn(pending, conflict.path);
    const choiceButton = (label, hint, disabled) => {
      const button = document.createElement("button");
      button.className = "secondary";
      button.textContent = label;
      button.disabled = disabled;
      button.title = disabled ? `Already queued, applied at the next sync. ${hint}` : hint;
      return button;
    };
    // The bulk buttons leave queued rows alone, so they cannot replace a choice already made.
    const open = group.items.filter((c) => !isQueued(c)).map((c) => c.path);
    for (const [action, label, hint] of groupChoices) {
      const button = choiceButton(`${label} all`, hint, !open.length);
      button.onclick = () => resolveConflicts(group.mappingId, open, action);
      bulk.append(button);
    }
    if (!groupChoices.length) bulk.append(acknowledge("Acknowledge all", group.items.map((c) => c.path)));
    const files = document.createElement("ul");
    for (const conflict of group.items) {
      const row = document.createElement("li");
      const buttons = el("div", "conflict-actions");
      row.append(el("span", "conflict-path", conflict.path), buttons);
      for (const [action, label, hint] of groupChoices) {
        const button = choiceButton(label, hint, isQueued(conflict));
        button.setAttribute("aria-label", `${label} for ${conflict.path}`);
        button.onclick = () => resolveConflicts(conflict.mappingId, [conflict.path], action);
        buttons.append(button);
      }
      if (groupChoices.length && isQueued(conflict)) {
        const chosen = choices.find(([action]) => action === pending[conflict.path])[1];
        row.append(el("span", "badge ok", `Queued: ${chosen}, applied at the next sync`));
      }
      if (!groupChoices.length) {
        const button = acknowledge("Acknowledge", [conflict.path]);
        button.setAttribute("aria-label", `Acknowledge ${conflict.path}`);
        buttons.append(button);
      }
      files.append(row);
    }
    const details = document.createElement("details");
    details.dataset.key = key;
    details.open = expanded.has(key);
    const count = group.items.length;
    const noun = groupChoices.length ? "conflict" : "sync problem";
    const queuedCount = count - open.length;
    details.append(el("summary", "", `${count} ${noun}${count === 1 ? "" : "s"}${queuedCount ? `, ${queuedCount} queued` : ""}`), files);
    const waiting = groupChoices.length > 0 && open.length > 0;
    const badge = !groupChoices.length ? el("span", "badge warn", "Not synced")
      : waiting ? el("span", "badge warn waiting", "Waiting for your input")
      : el("span", "badge ok", "Queued, applied at next sync");
    item.append(badge, el("h3", "", owner ? `${owner.remoteLabel} ⇄ ${owner.local}` : group.mappingId));
    if (waiting) item.append(el("p", "hint", "Choose what to keep for each file below. Nothing changes until you choose."));
    item.append(el("p", "conflict-reason", group.reason), bulk, details);
    return item;
  }));
  if (!conflicts.length) conflictList.replaceChildren(el("li", "empty", "No conflicts. Nothing to decide."));
  const help = $("#conflict-help");
  help.hidden = conflicts.every((c) => c.reason.startsWith("not synced: "));
  help.replaceChildren(...choices.flatMap(([, label, hint]) => [el("dt", "", label), el("dd", "", hint)]));

  $("#pick-remote").disabled = accounts.length === 0;
  $("#mapping-submit").disabled = accounts.length === 0;
  for (const control of [$("#pick-remote"), $("#mapping-submit")]) control.title = accounts.length ? "" : "Add an account first";
  markTab("messages", undecided.length);
  // The status line usually repeats a folder's error, so it counts only when no row does.
  markTab("activity", list.querySelectorAll('[data-state="Error"], [data-state="Needs your decision"]').length
    || Number($("#background-status").classList.contains("has-error")));
  markTab("settings", settingsList.querySelectorAll('[data-state="Error"]').length);
  const busy = mappings.filter(m => Number.isFinite(rank(m))).length;
  $("#stop-all").disabled = busy === 0;
  $("#stop-all").title = busy === 0 ? "Nothing is syncing" : "";
  $("#sync-now").disabled = !mappings.some(m => !m.error && !m.paused && !Number.isFinite(rank(m)) &&
    !["ignored", "missing"].includes(queue.jobs[m.id]?.state));
  $("#sync-now").title = !$("#sync-now").disabled ? "" : mappings.length ? "No folder is ready to sync" : "Add a sync folder in Settings first";
  const pending = mappings.find(m => !m.paused && queue.jobs[m.id]?.state === "missing");
  if (pending && !$("dialog[open]")) reviewMissing(pending);
  $("#queue-summary").textContent = busy ? `${busy - queue.waiting.length} active · ${queue.waiting.length} waiting` : "";
}

$("#account-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (accountForm.elements.username.disabled) return signIn(); // Enter in the short form
  const data = new FormData(event.currentTarget);
  const values = [data.get("server"), data.get("username"), data.get("password"), data.get("alias")];
  if (editing && (editing.server !== values[0] || editing.username !== values[1]) &&
      !confirm("Changing server or username pauses linked folders and resets sync history. Review destinations before resuming. Continue?")) return;
  const submit = $("#account-submit");
  const label = submit.textContent;
  submit.disabled = true;
  submit.textContent = "Checking account…";
  setStatus();
  $("#account-error").textContent = "";
  try {
    if (editing) await call("EditAccount", editing.id, ...values);
    else await call("AddAccount", ...values);
    accountDialog.close();
    setStatus("Account saved.");
    await refresh();
  } catch (error) { accountError(error); }
  finally {
    submit.disabled = false;
    if (submit.textContent === "Checking account…") submit.textContent = label;
  }
});

// All accounts are asked at once. Each shows its own progress, results or error.
$("#search-form").onsubmit = (event) => {
  event.preventDefault();
  const term = $("#search-term").value.trim();
  const make = (tag, properties) => Object.assign(document.createElement(tag), properties);
  $("#search-results").replaceChildren(...Array.from($("#account-select").options, (account) => {
    const group = make("div");
    const status = make("p", { role: "status" });
    const fail = (error) => { status.className = "has-error"; status.textContent = error.message; };
    const list = make("div", { className: "mapping-list" });
    const more = make("button", { type: "button", className: "secondary", textContent: "Show more", hidden: true });
    let cursor = 0;
    more.onclick = async () => {
      more.disabled = true;
      status.textContent = "Searching…";
      status.className = "";
      try {
        const page = await call("Search", account.value, term, cursor);
        list.append(...page.hits.map(row));
        cursor = page.next;
        more.hidden = !cursor;
        const found = list.children.length;
        status.textContent = found ? `${found}${cursor ? "+" : ""} found` : `Nothing found for “${term}”. Try a shorter part of the name.`;
      } catch (error) {
        fail(error);
      } finally {
        more.disabled = false;
      }
    };
    const row = (hit) => {
      const item = make("article", { className: "mapping" });
      const details = make("div", { className: "mapping-details" });
      const local = make("span", { textContent: hit.local ? "Local path: " : "Only on the server", className: hit.local ? "" : "badge" });
      if (hit.local) {
        const show = make("button", { type: "button", className: "text-button local-folder", title: "Show in file manager", textContent: hit.local });
        show.onclick = async () => {
          try { await call("ShowLocalFile", hit.local); }
          catch (error) { fail(error); }
        };
        local.append(show);
      }
      details.append(make("strong", { textContent: hit.name }), make("span", { textContent: hit.folder }), local);
      item.append(details);
      // The window opens links with a target in the default browser.
      if (hit.url) item.append(make("a", { className: "text-button", href: hit.url, target: "_blank", textContent: "Open on server" }));
      return item;
    };
    group.append(make("h3", { textContent: account.textContent }), status, list, more);
    more.onclick();
    return group;
  }));
};

const browser = $("#remote-browser");
let browseRequest = 0;
$("#pick-remote").onclick = () => {
  const account = $("#account-select").value;
  const folders = $("#remote-folders");
  const message = $("#remote-message");
  const select = $("#remote-select");
  const up = $("#remote-up");

  async function visit(parts) {
    const request = ++browseRequest;
    const path = parts.join("/");
    $("#remote-location").textContent = "/" + path;
    up.disabled = !parts.length;
    up.title = up.disabled ? "Already at the top folder" : "";
    up.onclick = () => visit(parts.slice(0, -1));
    select.disabled = true;
    select.title = "Wait until the folders are loaded";
    folders.replaceChildren();
    message.textContent = "Loading folders…";
    message.className = "";
    try {
      const names = await call("RemoteFolders", account, path);
      if (request !== browseRequest || !browser.open) return;
      message.textContent = names.length ? "Open a folder or select the current one." : "No subfolders. Use this folder, or go up one level.";
      for (const name of names) {
        const button = document.createElement("button");
        button.className = "secondary";
        button.textContent = name;
        button.onclick = () => visit([...parts, name]);
        folders.append(button);
      }
      select.disabled = false;
      select.title = "";
      select.onclick = () => {
        if ($("#account-select").value === account) $("#remote-path").value = path || ".";
        browser.close();
      };
    } catch (error) {
      if (request !== browseRequest) return;
      message.className = "load-error";
      select.title = "The folders could not be loaded";
      message.textContent = String(error);
    }
  }

  $("#remote-cancel").onclick = () => browser.close();
  browser.showModal();
  visit($("#remote-path").value.replaceAll("\\", "/").split("/").filter(part => part && part !== "."));
};

$("#pick-folder").addEventListener("click", async () => {
  try {
    const folder = await call("PickFolder", $("#local-path").value);
    if (folder) $("#local-path").value = folder;
  } catch (error) { $("#mapping-error").textContent = String(error); }
});

$("#mapping-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const data = new FormData(event.currentTarget);
  const values = [data.get("account"), data.get("remotePath"), data.get("local")];
  $("#mapping-error").textContent = "";
  setStatus();
  $("#mapping-submit").disabled = true;
  try {
    if (editingMapping) await call("EditMapping", editingMapping.id, ...values);
    else await call("AddMapping", ...values);
    mappingDialog.close();
    setStatus("Sync folder saved.");
    await refresh();
  } catch (error) {
    $("#mapping-error").textContent = String(error);
    $("#mapping-submit").disabled = false;
  }
});

$("#sync-now").onclick = () => queueAction("SyncNow");
$("#stop-all").onclick = () => queueAction("StopSync", "");
$("#parallel").onchange = event => queueAction("SetParallel", event.target.checked);
$("#cpu-level").onchange = event => queueAction("SetCPULevel", event.target.value);
if (navigator.userAgent.includes("Windows")) $("#start-login").nextSibling.textContent = " Start with Windows";
// The system keeps this one and can turn it off, so the Settings tab reads it again.
function loadStartAtLogin() {
  call("StartAtLogin").then((on) => { $("#start-login").checked = on; }).catch(showError);
}
loadStartAtLogin();
$("#start-login").onchange = async (event) => {
  const box = event.target;
  setStatus();
  try {
    await call("SetStartAtLogin", box.checked);
  } catch (error) {
    box.checked = !box.checked;
    showError(error);
  }
};
$("#tray-hide").onchange = async (event) => {
  const box = event.target;
  setStatus();
  try {
    await call("SetTrayHide", box.checked);
  } catch (error) {
    box.checked = !box.checked;
    showError(error);
  }
};
call("TrayHideEnabled").then((on) => { $("#tray-hide").checked = on; }).catch(showError);
call("TrayAvailable").then((ok) => {
  if (!ok) $("#tray-hide").parentElement.title = "No tray available: closing or minimizing does not hide the window";
}).catch(showError);

// First line is a file path: it keeps its tail when too long (".....dir/file.txt").
// Other lines are plain status text, cut at the end.
function renderProgress(element, text, isError = false) {
  element.classList.toggle("job-error", isError);
  const [first, ...rest] = String(text).split("\n");
  const children = [];
  if (rest.length) {
    const file = document.createElement("span");
    file.className = "job-file";
    file.title = first;
    file.append(Object.assign(document.createElement("bdi"), { dir: "ltr", textContent: first }));
    children.push(file);
  } else {
    children.push(Object.assign(document.createElement("span"), { className: "job-detail", textContent: first }));
  }
  for (const line of rest) {
    children.push(Object.assign(document.createElement("span"), { className: "job-detail", textContent: line }));
  }
  element.replaceChildren(...children);
}

// Folder selection tree: a flat list of loaded folders; expanding inserts children below.
let folderState = null;
const folderDialog = $("#folders-dialog");

async function editFolderSelection(mapping) {
  $("#folders-error").textContent = "";
  $("#folders-scope").textContent = mapping.local;
  setStatus();
  try {
    const nodes = await call("RemoteSubfolders", mapping.id, "");
    folderState = { mapping, items: nodes.map((n) => ({ ...n, depth: 0, open: false })) };
    renderFolderTree();
    folderDialog.showModal();
  } catch (error) {
    showError(error);
  }
}

function renderFolderTree() {
  const tree = $("#folders-tree");
  tree.replaceChildren(...folderState.items.map((item, index) => {
    const row = document.createElement("div");
    row.className = "folder-row";
    row.style.paddingLeft = `${item.depth * 20}px`;
    if (item.file) {
      const spacer = document.createElement("span");
      spacer.className = "folder-toggle";
      const label = document.createElement("label");
      label.className = "folder-check";
      const box = document.createElement("input");
      box.type = "checkbox";
      box.checked = item.checked;
      box.onchange = () => setFolderChecked(index, box.checked);
      const name = document.createElement("span");
      name.textContent = item.name;
      label.append(box, name);
      row.append(spacer, label);
      return row;
    }
    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.className = "text-button folder-toggle";
    toggle.textContent = item.open ? "▾" : "▸";
    toggle.setAttribute("aria-label", (item.open ? "Collapse " : "Expand ") + item.name);
    toggle.onclick = () => toggleFolder(index);
    const label = document.createElement("label");
    label.className = "folder-check";
    const box = document.createElement("input");
    box.type = "checkbox";
    box.checked = item.checked;
    box.onchange = () => setFolderChecked(index, box.checked);
    const name = document.createElement("span");
    name.textContent = item.name;
    label.append(box, name);
    row.append(toggle, label);
    return row;
  }));
  if (!folderState.items.length) tree.textContent = "No files or subfolders here. Nothing to choose.";
}

function folderDescendants(index) {
  const depth = folderState.items[index].depth;
  let end = index + 1;
  while (end < folderState.items.length && folderState.items[end].depth > depth) end++;
  return [index + 1, end];
}

async function toggleFolder(index) {
  const item = folderState.items[index];
  if (item.open) {
    // Keep the hidden rows, with their unsaved checkbox state, so collapsing loses nothing.
    const [from, to] = folderDescendants(index);
    item.stash = folderState.items.splice(from, to - from);
    item.open = false;
  } else if (item.stash) {
    folderState.items.splice(index + 1, 0, ...item.stash);
    item.stash = null;
    item.open = true;
  } else {
    try {
      const children = await call("RemoteSubfolders", folderState.mapping.id, item.rel);
      const rows = children.map((c) => ({ ...c, depth: item.depth + 1, open: false }));
      folderState.items.splice(index + 1, 0, ...rows);
      item.open = true;
    } catch (error) {
      $("#folders-error").textContent = String(error);
      return;
    }
  }
  renderFolderTree();
}

// Checking a folder also sets its loaded subfolders.
function setFolderChecked(index, checked) {
  const [from, to] = folderDescendants(index);
  for (let i = index; i < to; i++) setItemChecked(folderState.items[i], checked);
  renderFolderTree();
}

function setItemChecked(item, checked) {
  item.checked = checked;
  for (const hidden of item.stash || []) setItemChecked(hidden, checked);
}

// Visible rows plus the rows hidden under collapsed folders, in tree order.
function allFolderItems(items) {
  return items.flatMap((item) => [item, ...allFolderItems(item.stash || [])]);
}

$("#folders-cancel").onclick = () => folderDialog.close();

// Asked once after saving: unselected folders that already exist locally.
function askTrashExcluded(mapping, rels) {
  const dialog = $("#trash-excluded");
  $("#trash-excluded-question").textContent = `Unselected folders still exist locally in ${mapping.local}. Remove them?`;
  $("#trash-excluded-list").replaceChildren(...rels.map((rel) => {
    const item = document.createElement("li");
    item.textContent = rel;
    return item;
  }));
  $("#trash-excluded-error").textContent = "";
  dialog.querySelector('[name="excluded-local"][value="keep"]').checked = true;
  $("#keep-excluded").onclick = () => dialog.close();
  $("#confirm-excluded").onclick = async () => {
    const button = $("#confirm-excluded");
    button.disabled = true;
    const trash = dialog.querySelector('[name="excluded-local"]:checked').value === "trash";
    try {
      if (trash) await call("TrashExcludedFolders", mapping.id, rels);
      dialog.close();
      $("#settings-status").classList.remove("has-error");
      $("#settings-status").textContent = trash ? "Unselected local folders moved to trash." : "Unselected local folders kept.";
    } catch (error) {
      $("#trash-excluded-error").textContent = String(error);
    } finally {
      button.disabled = false;
      await refresh();
    }
  };
  dialog.showModal();
}
$("#folders-save").onclick = async () => {
  const button = $("#folders-save");
  button.disabled = true;
  try {
    const nodes = allFolderItems(folderState.items).map(({ rel, name, checked, file }) => ({ rel, name, checked, file: !!file }));
    const localExcluded = await call("SaveFolderSelection", folderState.mapping.id, nodes);
    folderDialog.close();
    const excluded = nodes.filter((n) => !n.checked).length;
    const selected = nodes.length - excluded;
    $("#settings-status").classList.remove("has-error");
    $("#settings-status").textContent = `Saved for ${folderState.mapping.local}: ${selected} folder${selected === 1 ? "" : "s"} selected, ${excluded} excluded. Applies on the next sync.`;
    if (localExcluded.length) askTrashExcluded(folderState.mapping, localExcluded);
  } catch (error) {
    $("#folders-error").textContent = String(error);
  } finally {
    button.disabled = false;
    await refresh();
  }
};

async function resolveConflicts(mappingId, paths, action) {
  setStatus();
  try {
    await call("ResolveConflicts", mappingId, paths, action);
    setStatus("Conflict decision queued.");
  } catch (error) {
    showError(error);
  } finally {
    await refresh();
  }
}

async function acknowledgeProblems(mappingId, paths, reason) {
  setStatus();
  try {
    await call("AcknowledgeProblems", mappingId, paths, reason);
  } catch (error) {
    showError(error);
  } finally {
    await refresh();
  }
}

async function queueAction(...args) {
  setStatus();
  try {
    await call(...args);
  } catch (error) {
    showError(error);
    await refresh();
  }
}

refresh().catch(showError);
mygo.on("ui:open-settings", () => showTab("settings"));
mygo.on("sync:update", update => {
  if (update.state === "progress") {
    const progress = document.getElementById("progress-" + update.mappingId);
    if (progress) renderProgress(progress, update.message);
    return;
  }
  if (update.state === "watching") {
    const line = document.getElementById("watcher-" + update.mappingId);
    // Without a message, a delayed sync was planned or dropped: the badge changes too.
    if (line && update.message) line.textContent = update.message;
    else refresh().catch(showError);
    return;
  }
  if (update.state !== "queue") {
    $("#background-status").textContent = update.message;
    $("#background-status").classList.toggle("has-error", update.state === "error" || update.state === "watch-error");
  }
  if (update.state === "trashed" || update.state === "error") {
    $("#settings-status").textContent = update.message;
    $("#settings-status").classList.toggle("has-error", update.state === "error");
  }
  refresh().catch(showError);
});

// The build, read once, for the debug footer and the About tab.
call("BuildInfo").then((b) => {
  $("#build-info").textContent = `commit ${b.commit.slice(0, 7)} · built ${b.date}`;
  $("#build-info").title = `commit ${b.commit}\nbuilt ${b.date}`;
  $("#about-version").textContent = b.version;
  $("#about-commit").textContent = b.commit;
  $("#about-date").textContent = b.date;
  $("#about-mygo").textContent = b.mygo;
  $("#about-runtime").textContent = b.runtime;
}).catch(() => {});

call("License").then((text) => { $("#license-text").textContent = text; }).catch(showError);

$("#check-update").onclick = async () => {
  const button = $("#check-update");
  const status = $("#update-status");
  button.disabled = true;
  button.title = "A check is already running.";
  status.classList.remove("has-error");
  status.textContent = "Checking…";
  try {
    const { state, latest } = await call("CheckForUpdate");
    status.textContent = {
      current: `You have the latest version (${latest}).`,
      newer: `Version ${latest} is available. You have ${$("#about-version").textContent}.`,
      development: `This is a development build, newer than the latest release (${latest}).`,
      unknown: `The latest release is ${latest}. This build has no version number to compare.`,
    }[state];
  } catch (error) {
    status.classList.add("has-error");
    status.textContent = error.message ?? error;
  }
  button.disabled = false;
  button.title = "";
};

// Debug footer: app CPU, memory and transfer rates, refreshed every 2 seconds.
setInterval(async () => {
  try {
    const s = await call("Stats");
    $("#live-stats").textContent = `${s.cpu < 0 ? "" : `CPU ${s.cpu.toFixed(0)}% · `}Mem ${s.memMB.toFixed(0)} MB · ↓ ${s.downKB.toFixed(0)} KB/s · ↑ ${s.upKB.toFixed(0)} KB/s`;
  } catch {}
}, 2000);
