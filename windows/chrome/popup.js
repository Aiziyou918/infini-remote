const state = document.getElementById("state");
const site = document.getElementById("site");
const allow = document.getElementById("allow");
const stop = document.getElementById("stop");

async function showState() {
  const info = await chrome.runtime.sendMessage({kind: "state"});
  state.textContent = info.sites.length ? "已连接 · " + info.sites.join("、") : info.message || "尚未连接";
}

async function setup() {
  await showState();
  const [tab] = await chrome.tabs.query({active: true, currentWindow: true});
  if (!tab?.url?.startsWith("https://") || tab.incognito) {
    site.textContent = "请先打开普通窗口中的 HTTPS 网站";
    return;
  }
  const url = new URL(tab.url);
  site.textContent = url.origin;
  allow.disabled = false;
  allow.onclick = async () => {
    allow.disabled = true;
    try {
      const granted = await chrome.permissions.request({origins: ["https://" + url.hostname + "/*"]});
      if (!granted) throw new Error("未授予网站权限");
      const reply = await chrome.runtime.sendMessage({kind: "allow", origin: url.origin, windowId: tab.windowId, tabId: tab.id});
      if (reply.error) throw new Error(reply.error);
      await showState();
    } catch (error) {
      state.textContent = error.message;
    } finally {
      allow.disabled = false;
    }
  };
}
stop.onclick = async () => {
  await chrome.runtime.sendMessage({kind: "stop"});
  const {origins} = await chrome.permissions.getAll();
  if (origins?.length) await chrome.permissions.remove({origins});
  await showState();
};
chrome.runtime.onMessage.addListener(message => {
  if (message.kind === "changed") showState().catch(() => {});
});
setup().catch(error => { state.textContent = error.message; });
