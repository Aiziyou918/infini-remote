const state = document.getElementById("state");
const site = document.getElementById("site");
const allow = document.getElementById("allow");
const all = document.getElementById("all");
const stop = document.getElementById("stop");
const allWeb = ["http://*/*", "https://*/*"];
let busy = false;
let current;

function report(error) {
  state.textContent = error.message || String(error);
}

async function showState() {
  const info = await chrome.runtime.sendMessage({kind: "state"});
  state.textContent = info.all ? "已连接 · 所有 HTTP 和 HTTPS 网站" :
    info.sites.length ? "已连接 · " + info.sites.join("、") : info.message || "尚未连接";
  all.disabled = busy || !!info.all;
  allow.disabled = busy || !!info.all || !current || info.sites.includes(current.origin);
  stop.disabled = busy;
}

async function setup() {
  // Unpacked updates need a reload to activate the new optional hosts.
  if (!chrome.runtime.getManifest().optional_host_permissions?.includes("http://*/*")) {
    state.textContent = "更新已就绪。重新加载后再打开扩展选择网站范围。";
    site.hidden = allow.hidden = true;
    all.textContent = "重新加载扩展";
    all.disabled = false;
    all.onclick = () => chrome.runtime.reload();
    return;
  }
  const [tab] = await chrome.tabs.query({active: true, currentWindow: true});
  if (!tab || tab.incognito) throw new Error("请在普通窗口打开扩展");
  if (/^https?:\/\//.test(tab.url || "")) current = new URL(tab.url);
  site.textContent = current ? current.origin : "当前页不是普通网站，可连接所有网站";
  async function connect(wide) {
    if (busy) return;
    busy = all.disabled = allow.disabled = stop.disabled = true;
    const origins = wide ? allWeb : [current.protocol + "//" + current.hostname + "/*"];
    try {
      const granted = await chrome.permissions.request({origins});
      if (!granted) throw new Error("未授予网站权限");
      const reply = await chrome.runtime.sendMessage({
        kind: wide ? "allowAll" : "allow", origin: current?.origin, windowId: tab.windowId, tabId: tab.id
      });
      if (reply.error) throw new Error(reply.error);
      busy = false;
      await showState();
    } catch (error) {
      busy = false;
      await showState();
      report(error);
    }
  }
  all.onclick = () => connect(true);
  allow.onclick = () => connect(false);
  chrome.runtime.onMessage.addListener(message => {
    if (message.kind === "changed") showState().catch(report);
  });
  await showState();
}
stop.onclick = async () => {
  try {
    await chrome.runtime.sendMessage({kind: "stop"});
    const {origins} = await chrome.permissions.getAll();
    if (origins?.length && !(await chrome.permissions.remove({origins})))
      throw new Error("连接已经停止，请在 Chrome 扩展设置中检查残留的网站权限");
    await showState();
  } catch (error) { report(error); }
};
setup().catch(report);
