// No permission for cookies, history, debugger, or a list of the user's tabs.
// The popup selects either specific origins or all web sites for this connection.
const sites = new Map();
const pages = new Map();
const allWeb = ["http://*/*", "https://*/*"];
let allWindow = null;
let port = null;
let message = "";

function ensure(ok, reason) {
  if (!ok) throw new Error(reason);
}
function notify() {
  chrome.action.setBadgeText({text: allWindow !== null ? "ALL" : sites.size ? "ON" : ""});
  chrome.runtime.sendMessage({kind: "changed"}).catch(() => {});
}
function stop(reason) {
  const old = port;
  port = null;
  allWindow = null;
  pages.clear();
  sites.clear();
  message = reason;
  old?.disconnect();
  notify();
}
function forget(tabId) {
  for (const [id, page] of pages) if (page.tabId === tabId) pages.delete(id);
}
chrome.tabs.onActivated.addListener(({tabId}) => forget(tabId));
chrome.tabs.onRemoved.addListener(forget);
chrome.tabs.onDetached.addListener(forget);
chrome.tabs.onReplaced.addListener((added, removed) => forget(removed));
chrome.windows.onRemoved.addListener(id => {
  if (allWindow === id) allWindow = null;
  for (const [origin, win] of sites) if (win === id) sites.delete(origin);
  if (allWindow === null && !sites.size && port) stop("授权窗口已关闭");
  else notify();
});
chrome.permissions.onRemoved.addListener(() => stop("网站授权已撤销"));

async function approve(m) {
  const wide = m.kind === "allowAll";
  const tab = await chrome.tabs.get(m.tabId);
  const win = await chrome.windows.get(m.windowId);
  ensure(tab.active && tab.windowId === win.id && !win.incognito && win.type === "normal",
    "请从普通窗口的当前标签页授权");
  if (wide) {
    ensure(await chrome.permissions.contains({origins: allWeb}), "请先在 Chrome 允许所有普通网站");
  } else {
    const url = new URL(tab.url);
    ensure(url.origin === m.origin && await allowed(url), "请先授予当前网站权限");
  }
  if (!port) {
    const channel = chrome.runtime.connectNative("com.infini_remote.browser");
    port = channel;
    channel.onDisconnect.addListener(() => {
      const error = chrome.runtime.lastError;
      if (channel === port) stop(error ? "本机桥接未连接，请检查注册和浏览器配置" : "连接已关闭");
    });
    channel.onMessage.addListener(async request => {
      let reply;
      try {
        const data = await dispatch(request, channel);
        reply = {data};
      } catch (e) {
        reply = {error: String(e.message).slice(0, 512), unknown: !!e.unknown};
      }
      if (port === channel) channel.postMessage({id: request.id, ...reply});
    });
  }
  if (wide) allWindow = win.id;
  else sites.set(m.origin, win.id);
  notify();
}

chrome.runtime.onMessage.addListener((m, sender, respond) => {
  if (sender.url !== chrome.runtime.getURL("popup.html")) return;
  if (m.kind === "stop") stop("已停止");
  if (m.kind === "allow" || m.kind === "allowAll") {
    approve(m).then(() => respond({}), e => respond({error: e.message}));
    return true;
  }
  respond({sites: [...sites.keys()], all: allWindow !== null, message});
});

function allowed(url) {
  if (!["https:", "http:"].includes(url.protocol) || url.username || url.password) return false;
  return chrome.permissions.contains({origins: [url.protocol + "//" + url.hostname + "/*"]});
}
async function inactive(id, page, channel) {
  const tab = await chrome.tabs.get(page.tabId);
  if (tab.active || tab.incognito || tab.windowId !== page.windowId) pages.delete(id);
  const owner = page.wide ? allWindow : sites.get(page.origin);
  ensure(port === channel && pages.get(id) === page && owner === page.windowId,
    "Page released or taken over. Do not interact with the user's tab.");
  return tab;
}
async function dispatch(req, channel) {
  const action = req.action;
  if (action === "status") return {connected: true, pages: [...pages.keys()],
    scope: allWindow === null ? "sites" : "all_web", version: chrome.runtime.getManifest().version};
  if (action === "open") {
    const url = new URL(req.url);
    const wide = allWindow !== null;
    const windowId = wide ? allWindow : sites.get(url.origin);
    ensure(windowId !== undefined && await allowed(url) && port === channel,
      "Approve this HTTP(S) site or all websites in the Chrome extension first.");
    ensure(pages.size < 8, "Close an agent page first.");
    const tab = await chrome.tabs.create({windowId, active: false, url: "about:blank"});
    ensure(port === channel && !tab.active && !tab.incognito, "The background page is unavailable.");
    const id = crypto.randomUUID();
    const page = {tabId: tab.id, windowId, origin: url.origin, wide};
    pages.set(id, page);
    try {
      await inactive(id, page, channel);
      await chrome.tabs.update(tab.id, {muted: true, url: url.href});
      await inactive(id, page, channel);
      return {page_id: id, origin: page.origin};
    } catch (e) {
      pages.delete(id);
      e.unknown = true;
      throw e;
    }
  }
  const id = req.page_id;
  const page = pages.get(id);
  ensure(page, "No such agent page. It may have been taken over.");
  const tab = await inactive(id, page, channel);
  if (action === "close") {
    pages.delete(id);
    await chrome.tabs.remove(tab.id);
    return {closed: true};
  }
  ensure(["read", "fill", "click"].includes(action), "Unsupported action.");
  ensure(tab.status === "complete" && !tab.pendingUrl, "Page loading. Read again after it settles.");
  const read = action === "read";
  const url = tab.url && new URL(tab.url);
  ensure(url && (url.origin === page.origin || (read && page.wide)) && await allowed(url),
    "Navigation left the approved site or changed origin. Read an approved page before acting.");
  ensure(read || (page.documentId && page.url === tab.url && req.ref), "Read the current document first.");
  const target = {tabId: tab.id};
  if (!read) target.documentIds = [page.documentId];
  page.documentId = null;
  await inactive(id, page, channel);
  try {
    const [injection] = await chrome.scripting.executeScript({
      target, world: "ISOLATED", func: pageAction,
      args: [tab.url, action, req.ref || "", req.text || "", page.wide]
    });
    const result = injection?.result;
    ensure(result, "Document changed or scripting is unavailable.");
    const after = await inactive(id, page, channel);
    if (result.error) return Promise.reject(new Error(result.error));
    if (read) {
      ensure(after.url === tab.url && !after.pendingUrl && await allowed(url) && port === channel,
        "Page changed during read. Read again.");
      page.origin = url.origin;
      page.documentId = injection.documentId;
      page.url = tab.url;
    }
    return {page_id: id, origin: page.origin, ...result};
  } catch (e) {
    e.unknown = !read;
    throw e;
  }
}

// Runs only in the top frame's isolated world. Never evaluate caller-supplied
// selectors or code. A ref binds to one DOM node and its observed identity.
function pageAction(url, action, ref, text, wide) {
  if (location.href !== url || document.visibilityState !== "hidden" || document.hasFocus())
    return {error: "The page changed or is visible. User control takes priority."};
  const state = globalThis;
  const label = el => (el.getAttribute("aria-label") || el.labels?.[0]?.innerText ||
    el.placeholder || el.innerText || el.title || "").trim().slice(0, 160);
  const kind = el => {
    if (!el.isConnected || el.matches(":disabled,[aria-disabled=true]") ||
        el.closest("[hidden],[inert],[aria-hidden=true]") || !el.getClientRects().length ||
        getComputedStyle(el).visibility !== "visible") return "";
    if (el.matches("input,textarea")) {
      if (el.readOnly || !["textarea","text","search","url","email","tel"].includes(el.type) ||
          /password|one-time-code|cc-|webauthn/i.test(el.autocomplete)) return "";
      return "fill";
    }
    if (el.closest("a[download]") || el.closest("form")?.target && el.closest("form").target !== "_self") return "";
    if (el.matches("a[href]")) {
      try {
        const link = new URL(el.href);
        if ((!wide && link.origin !== location.origin) || link.username || link.password ||
            !["http:", "https:"].includes(link.protocol)) return "";
      } catch { return ""; }
    }
    if ([el.target, el.formTarget, document.querySelector("base[target]")?.target].some(t => t && t !== "_self")) return "";
    return "click";
  };
  if (action === "read") {
    const controls = [];
    state.infiniRefs = new Map();
    for (const el of document.querySelectorAll("a[href],button,input,textarea,[role=button]")) {
      const op = kind(el);
      if (!op) continue;
      const token = crypto.randomUUID();
      const name = label(el);
      state.infiniRefs.set(token, {el, op, name, href: el.href, form: el.form?.action, time: Date.now()});
      controls.push({ref: token, action: op, name, role: el.getAttribute("role") || el.localName});
      if (controls.length >= 120) break;
    }
    return {title: document.title.slice(0, 250), text: (document.body?.innerText || "").slice(0, 24000), controls};
  }
  const entry = state.infiniRefs?.get(ref);
  state.infiniRefs = null;
  if (!entry || Date.now() - entry.time > 60000 || entry.op !== action ||
      kind(entry.el) !== action || entry.name !== label(entry.el) ||
      entry.el.href !== entry.href || entry.el.form?.action !== entry.form)
    return {error: "Stale control. Read the page again."};
  const el = entry.el;
  if (action === "fill") {
    const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(proto, "value").set.call(el, text);
    el.dispatchEvent(new Event("input", {bubbles: true, composed: true}));
    el.dispatchEvent(new Event("change", {bubbles: true}));
    return {dispatched: true, value_matches: el.value === text};
  }
  if (action === "click") {
    el.click();
    return {dispatched: true};
  }
  return {error: "Unsupported action."};
}
