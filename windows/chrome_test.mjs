import {test} from "node:test";
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {runInNewContext} from "node:vm";
import {randomUUID} from "node:crypto";

const load = file => readFileSync(new URL("./chrome/" + file, import.meta.url), "utf8");
const manifest = JSON.parse(load("manifest.json"));
const events = () => ({addListener(fn) {this.emit = fn;}});
function fixture(wide = true) {
  const tabs = new Map([[1,{id:1,windowId:7,active:true,url:"https://one.example/"}]]);
  let seq = 1;
  const channel = {onDisconnect:events(),onMessage:events(),disconnect(){},postMessage(m){this.reply=m;}};
  const chrome = {
    action:{setBadgeText(){}},
    permissions:{onRemoved:events(),contains:async ({origins})=>wide || origins.every(s=>s==="https://one.example/*")},
    runtime:{onMessage:events(),getManifest:()=>manifest,connectNative:()=>channel,getURL:p=>"chrome-extension://test/"+p,sendMessage:async()=>{}},
    tabs:{onActivated:events(),onDetached:events(),onRemoved:events(),onReplaced:events(),
      get:async id=>({...tabs.get(id)}),
      create:async t=>{assert.equal(t.active,false);const v={...t,id:++seq,status:"complete"};tabs.set(seq,v);return v;},
      update:async (id,p)=>Object.assign(tabs.get(id),p),remove:async id=>{assert.notEqual(id,1);tabs.delete(id);}},
    windows:{get:async id=>({id,type:"normal"}),onRemoved:events()},
    scripting:{executeScript:async ({target,args})=>{
      assert.notEqual(target.tabId,1);
      assert.equal(tabs.get(target.tabId).active,false);
      return [{documentId:"doc",result:{title:args[0]}}];
    }}
  };
  runInNewContext(load("worker.js"),{chrome,URL,crypto:{randomUUID}});
  const popup = kind => new Promise(resolve=>chrome.runtime.onMessage.emit(
    {kind,tabId:1,windowId:7,origin:"https://one.example"},
    {url:chrome.runtime.getURL("popup.html")},resolve));
  async function call(action,params={}) {
    await channel.onMessage.emit({id:"test",action,...params});
    if(channel.reply.error) throw Error(channel.reply.error);
    return channel.reply.data;
  }
  return {chrome,tabs,popup,call};
}

test("a single site and a Chrome permission alone never open another origin",async()=>{
  for (const wide of [false,true]) {
    const {popup,call,tabs}=fixture(wide);
    if(!wide) assert.ok((await popup("allowAll")).error);
    await popup("allow");
    assert.equal((await call("status")).scope,"sites");
    await assert.rejects(call("open",{url:"https://two.example/"}));
    const page=await call("open",{url:"https://one.example/"});
    tabs.get(2).url="https://two.example/";
    await assert.rejects(call("read",page));
  }
});
test("all-web permits both schemes and requires a new read after navigation",async()=>{
  const {chrome,popup,call,tabs}=fixture();
  assert.deepEqual(manifest.optional_host_permissions.sort(),["http://*/*","https://*/*"]);
  await popup("allowAll");
  assert.equal((await call("status")).scope,"all_web");
  for (const url of ["file:///etc/hosts","chrome://extensions/","javascript:void(0)","https://name:pass@one.example/"])
    await assert.rejects(call("open",{url}));
  const page=await call("open",{url:"https://two.example/"});
  await call("read",page);
  tabs.get(2).url="https://three.example/";
  await assert.rejects(call("click",{...page,ref:"old"}));
  assert.equal((await call("read",page)).origin,"https://three.example");
  await call("close",page);
  const local=await call("open",{url:"http://localhost:8080/"});
  chrome.tabs.onActivated.emit({tabId:3});
  await assert.rejects(call("close",local));
  assert.equal(tabs.get(3).url,"http://localhost:8080/");
  assert.equal(tabs.get(1).active,true);
  chrome.permissions.onRemoved.emit();
  assert.equal((await popup("state")).all,false);
});

test("stopping the connection or closing its window clears all-web scope",async()=>{
  for (const operation of ["stop","close"]) {
    const {chrome,popup,call}=fixture();
    await popup("allowAll");
    const page=await call("open",{url:"https://two.example/"});
    if (operation==="stop") await popup("stop");
    else chrome.windows.onRemoved.emit(7);
    assert.equal((await popup("state")).all,false);
    await popup("allow");
    await assert.rejects(call("read",page));
    await assert.rejects(call("open",{url:"https://two.example/"}));
  }
});
