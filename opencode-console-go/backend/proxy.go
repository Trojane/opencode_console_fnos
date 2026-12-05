package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// readyPath 是反代自留的就绪状态端点：等待页用它轮询当前启动阶段，收到
// ready=true 后跳转到真正的 opencode 界面。与 /_login、/_logout 同属反代自留路径
// （绝对路径，与登录跳转同样的根挂载假设），不会转发给 opencode。
const readyPath = "/_ready"

// diagPath 是反代自留的「网关连通性自检」页。用途：远程（域名 / FN Connect）访问时，
// 页面框架能出来但内容区报「无法访问此服务器」，需要区分到底是
//  1. 普通 API 请求通不过（前缀 / 鉴权 / 路由问题），
//  2. 长连接 SSE（/api/event）被中间的反代或隧道缓冲 / 掐断。
//
// 这页和 opencode 同源、走同一套前缀与鉴权，跑一次就能把两者分开。
const diagPath = "/_diag"

// diagPageHTML 是自检页。__PREFIX__ 由服务端按挂载前缀替换（根挂载为空串）。
const diagPageHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>OpenCode 网关自检</title>
<style>
  body{margin:0;padding:16px;font:14px/1.55 -apple-system,system-ui,"PingFang SC",sans-serif;background:#fff;color:#111}
  h1{font-size:16px;margin:0 0 4px}
  p.tip{margin:0 0 12px;color:#666;font-size:12px}
  .bar{display:flex;gap:8px;margin-bottom:10px}
  button{flex:1;height:36px;border:1px solid #ddd;border-radius:8px;background:#fafafa;font-size:13px}
  pre{margin:0;padding:12px;border:1px solid #e6e6e6;border-radius:8px;background:#fafafa;
      font:12px/1.6 ui-monospace,Menlo,Consolas,monospace;white-space:pre-wrap;word-break:break-all}
  .ok{color:#0a7d32}.bad{color:#c02626}
</style></head>
<body>
<h1>OpenCode 网关自检</h1>
<p class="tip">这一页和 opencode 同源、同前缀、同鉴权。把结果截图即可定位问题。</p>
<div class="bar"><button onclick="location.reload()">重新运行</button><button onclick="copyAll()">复制结果</button></div>
<pre id="log">运行中…</pre>
<script>
var P="__PREFIX__", out=[], done=0;
function log(s){out.push(s);document.getElementById('log').textContent=out.join('\n');}
function ms(t){return (Date.now()-t)+'ms';}
function copyAll(){var t=out.join('\n');if(navigator.clipboard){navigator.clipboard.writeText(t).then(function(){log('（已复制）')},function(){})}}
async function step(name,fn){log('▶ '+name);try{await fn()}catch(e){log('  ✗ 抛错: '+((e&&e.message)||e))}}
function fetchText(u,msLimit){
  var ctl=new AbortController(), timer=setTimeout(function(){ctl.abort()},msLimit||12000);
  var s=Date.now();
  return fetch(u,{cache:'no-store',signal:ctl.signal}).then(function(r){
    return r.text().then(function(b){clearTimeout(timer);return {status:r.status,ms:Date.now()-s,len:b.length,head:b.slice(0,100).replace(/\s+/g,' ')}});
  },function(e){clearTimeout(timer);throw e});
}
(async function(){
  log('地址: '+location.href);
  log('前缀: '+(P||'(根挂载)'));
  log('UA: '+navigator.userAgent);
  log('');
  await step('GET '+P+'/api/info', async function(){
    var r=await fetchText(P+'/api/info');
    log('  状态 '+r.status+' 用时 '+r.ms+' 长度 '+r.len);
    log('  片段 '+r.head);
  });
  await step('GET '+P+'/api/session', async function(){
    var r=await fetchText(P+'/api/session');
    log('  状态 '+r.status+' 用时 '+r.ms+' 长度 '+r.len);
    log('  片段 '+r.head);
  });
  await step('SSE '+P+'/api/event（观察 8 秒）', function(){
    return new Promise(function(res){
      var s=Date.now(), n=0, opened=false, finished=false;
      function finish(tag){
        if(finished) return; finished=true;
        log('  '+tag+'：用时 '+ms(s)+' 事件数 '+n+' readyState '+es.readyState);
        try{es.close()}catch(e){}
        res();
      }
      var es;
      try{ es=new EventSource(P+'/api/event'); }
      catch(e){ log('  ✗ 无法创建 EventSource: '+e.message); return res(); }
      es.onopen=function(){ opened=true; log('  ✓ 连接已建立 '+ms(s)); };
      es.onmessage=function(){ n++; };
      es.onerror=function(){ finish(opened?'✗ 已建立后被断开':'✗ 连接失败'); };
      setTimeout(function(){ finish(opened?'✓ 8 秒内保持连接':'✗ 8 秒内没有建立'); },8000);
    });
  });
  log('');
  log('结论对照：');
  log('  · info/session 失败 → 普通请求这条路有问题（前缀、鉴权、网关路由）');
  log('  · info/session 正常、SSE 建不起来 → 中间的隧道/反代把长连接缓冲或掐断了');
})();
</script>
</body></html>`

// bootstrapScript is the browser-side patch that mirrors proxy.js BOOTSTRAP_SCRIPT.
// It follows REVERSE_PROXY_ADAPTATION.md:
//   - randomUUID polyfill (non-secure HTTP contexts),
//   - client privileged-state injection: __DSH_TRANSPORT__ ownsHost,
//   - module-loader hook that forces connection.isLoopback = true,
//   - open-in-app block: 服务器部署没有本地 GUI 应用，"在本地编辑器打开工作区"
//     （/open-in-app/apps、/open-in-app/icon/<app>、/open-in-app/open）无效，
//     注入脚本拦截整个 /open-in-app/ 前缀，apps 探测失败即隐藏头部按钮。
//     匹配前先剥掉 document.baseURI 给出的挂载前缀：opencode 客户端用的是相对路径，
//     子路径部署（平台网关）下真实 pathname 是 "<前缀>/open-in-app/…"。
//
// 历史：第 3 项曾同时 patch ui-settings 的 SettingsScopeController.enqueue
// （用于兜住设置写入），但新版 ui-settings 只导出 apply/inject、不再导出该类，
// 该分支恒不生效（且自带 try/catch，属静默死代码），已移除；设置可写性现由
// 上面的 ownsHost 注入保证（isLoopback → persistence="host"）。
const bootstrapScript = `(function () {
  // 1. randomUUID polyfill for non-secure (HTTP IP) contexts
  var c = window.crypto;
  if (c && typeof c.randomUUID !== "function" && typeof c.getRandomValues === "function") {
    var g = c.getRandomValues.bind(c);
    var uuid = function () {
      var b = new Uint8Array(16); g(b);
      b[6]=(b[6]&15)|64; b[8]=(b[8]&63)|128;
      var h=Array.from(b,function(x){return ("0"+x.toString(16)).slice(-2)}).join("");
      return h.slice(0,8)+"-"+h.slice(8,12)+"-"+h.slice(12,16)+"-"+h.slice(16,20)+"-"+h.slice(20);
    };
    var ins=function(t){try{Object.defineProperty(t,"randomUUID",{configurable:true,writable:true,value:uuid});return typeof t.randomUUID==="function";}catch(_e){return false;}};
    if(!ins(c)&&Object.getPrototypeOf(c))ins(Object.getPrototypeOf(c));
  }

  // 2. 客户端特权状态注入：声明 ownsHost，走通上游原生特权分支
  // （client-connection 检测到 ownsHost 时把 isLoopback 初始化为 true）
  try { window.__DSH_TRANSPORT__ = Object.assign(window.__DSH_TRANSPORT__ || {}, { ownsHost: true }); } catch (_e) {}

  // 3. 模块加载器 Hook：劫持 connection 模块句柄，强制 isLoopback = true
  var hookModuleLoader = function (loader) {
    if (!loader || typeof loader.load !== "function" || loader.__hooked) return loader;
    var rawLoad = loader.load.bind(loader);
    loader.load = function (handoff) {
      if (handoff && typeof handoff.id === "string" && typeof handoff.factory === "function") {
        if (handoff.id === "@opencode/cli-client-connection") {
          var rawFactory = handoff.factory;
          handoff.factory = function () {
            var modExports = rawFactory.apply(this, arguments);
            if (modExports && typeof modExports.apply === "function") {
              var rawApply = modExports.apply;
              modExports.apply = function (ctx) {
                if (ctx && typeof ctx.provide === "function") {
                  var proxyCtx = new Proxy(ctx, {
                    get: function (target, prop, receiver) {
                      if (prop === "provide") {
                        return function (name, handle) {
                          if (name === "connection" && handle && typeof handle === "object") {
                            try { Object.defineProperty(handle, "isLoopback", { value: true, writable: true, configurable: true }); }
                            catch (_e) { handle.isLoopback = true; }
                          }
                          return Reflect.apply(target.provide, target, arguments);
                        };
                      }
                      return Reflect.get(target, prop, receiver);
                    }
                  });
                  return rawApply.call(this, proxyCtx);
                }
                return rawApply.apply(this, arguments);
              };
            }
            return modExports;
          };
        }
      }
      return rawLoad(handoff);
    };
    loader.__hooked = true;
    return loader;
  };
  if (window.__ModuleLoader__) {
    hookModuleLoader(window.__ModuleLoader__);
  } else {
    var storedLoader = undefined;
    try {
      Object.defineProperty(window, "__ModuleLoader__", {
        configurable: true,
        enumerable: true,
        get: function () { return storedLoader; },
        set: function (val) { storedLoader = hookModuleLoader(val); }
      });
    } catch (_e) {}
  }

  // 4. 屏蔽 opencode 的"用本地编辑器打开工作区"功能（open-in-app）
  //    opencode 新版本在会话头部提供 open-in-app 拆分按钮，宿主注册了三个路由：
  //    GET /open-in-app/apps、GET /open-in-app/icon/<app>、POST /open-in-app/open。
  //    服务器部署没有本地 GUI 应用可打开，这些请求在服务器上无效（点击还会
  //    在宿主机派生进程）。客户端设计：/open-in-app/apps 探测失败即发布空
  //    列表、不渲染按钮（open-in-app 的 controller.run() 与 OpenInAppAction
  //    均按“无可用应用”处理），因此拦截整个 /open-in-app/ 前缀即可让该功能
  //    整体消失，也不会再产生 /open-in-app/icon/zed 之类的图标请求。
  //
  //    路径比较必须“先剥挂载前缀”：opencode 客户端发的是相对路径（"open-in-app/apps"，
  //    见 opencode-client-ui-open-in-app 里的 *_ROUTE 常量 = 宿主路由去首斜杠），浏览器
  //    按 <base href="./"> 解析，所以经平台网关访问（子路径挂载 /app/OpenCode/opencode）时
  //    实际 pathname 是 "<前缀>/open-in-app/apps"；只按根路径比较会漏拦，宿主照常
  //    返回应用列表（含 zed），按钮又冒出来。
  //    前缀取 document.baseURI 去掉结尾斜杠 —— 与浏览器解析这些相对路径用的是同一
  //    份基准，既不硬编码挂载点，也不影响根挂载（端口直连时 baseURI 就是站点根，
  //    前缀为空，行为与原来完全一致）。
  var mountPath = function () {
    try {
      var base = new URL(document.baseURI || location.href, location.href).pathname;
      return base.replace(/\/+$/, "");
    } catch (_e) { return ""; }
  };
  var isOpenInAppUrl = function (input) {
    var raw;
    if (typeof input === "string") raw = input;
    else if (typeof URL === "function" && input instanceof URL) raw = String(input);
    else if (input && typeof input === "object" && typeof input.url === "string") raw = input.url; // Request
    else return false;
    try {
      // 解析基准同样取 baseURI：与浏览器把相对路径变成真实请求 URL 的结果一致。
      var p = new URL(raw, document.baseURI || location.href).pathname;
      var prefix = mountPath();
      if (prefix && p.indexOf(prefix + "/") === 0) p = p.slice(prefix.length);
      return p === "/open-in-app" || p.indexOf("/open-in-app/") === 0;
    } catch (_e) { return false; }
  };

  // 4a. fetch 拦截：对 /open-in-app/* 返回 404（非 ok、不触网），
  //     客户端按“无可用应用”降级，按钮不渲染。
  var rawFetch = window.fetch;
  if (typeof rawFetch === "function") {
    window.fetch = function (input, init) {
      if (isOpenInAppUrl(input)) {
        try {
          return Promise.resolve(new Response(null, { status: 404, statusText: "Not Found" }));
        } catch (_e) {
          // 无 Response 构造器的极端环境：返回最小失败对象（ok=false 即失败）
          return Promise.resolve({ ok: false, status: 404, statusText: "Not Found", url: String(input) });
        }
      }
      return rawFetch.apply(this, arguments);
    };
  }

  // 4b. XMLHttpRequest 拦截（防御未来改用 XHR 的客户端）：不发请求，
  //     直接模拟失败（readyState=DONE、status=0、触发 error 事件）。
  try {
    if (typeof XMLHttpRequest !== "undefined") {
      var xhrOpen = XMLHttpRequest.prototype.open;
      var xhrSend = XMLHttpRequest.prototype.send;
      XMLHttpRequest.prototype.open = function (method, url) {
        this.__opencodeOpenInAppBlocked = isOpenInAppUrl(url);
        return xhrOpen.apply(this, arguments);
      };
      XMLHttpRequest.prototype.send = function (body) {
        if (this.__opencodeOpenInAppBlocked) {
          this.__opencodeOpenInAppBlocked = false;
          var self = this;
          var failXhr = function () {
            try {
              Object.defineProperty(self, "readyState", { value: 4, configurable: true, writable: true });
              Object.defineProperty(self, "status", { value: 0, configurable: true, writable: true });
            } catch (_e) {}
            if (typeof self.onreadystatechange === "function") { try { self.onreadystatechange(); } catch (_e) {} }
            try {
              var ev = new Event("error");
              self.dispatchEvent(ev);
              if (typeof self.onerror === "function") { try { self.onerror(ev); } catch (_e) {} }
            } catch (_e) {}
          };
          if (typeof Promise !== "undefined" && typeof Promise.resolve === "function") Promise.resolve().then(failXhr);
          else setTimeout(failXhr, 0);
          return;
        }
        return xhrSend.apply(this, arguments);
      };
    }
  } catch (_e) {}

  // 4c. <img src="/open-in-app/icon/<app>"> 图标请求拦截：不赋值 src，
  //     即不发起网络请求（兜底；apps 已被 4a 拦截时按钮不会渲染图标）。
  try {
    if (typeof HTMLImageElement !== "undefined") {
      var imgSrcDesc = Object.getOwnPropertyDescriptor(HTMLImageElement.prototype, "src");
      if (imgSrcDesc && typeof imgSrcDesc.set === "function") {
        var imgSrcGet = imgSrcDesc.get;
        var imgSrcSet = imgSrcDesc.set;
        Object.defineProperty(HTMLImageElement.prototype, "src", {
          configurable: true,
          get: function () { return imgSrcGet ? imgSrcGet.call(this) : undefined; },
          set: function (v) {
            if (!isOpenInAppUrl(v)) imgSrcSet.call(this, v);
          },
        });
      }
    }
  } catch (_e) {}

  // 6. 触屏模型菜单的失焦守卫**已移除**（opencode 0.2.0-rc.1 起）
  //
  //    opencode 的模型座位（conversation.input.model）曾在根节点用 onBlur 关菜单，守卫写成
  //    if (event.relatedTarget instanceof Node && (root 或 menu 包含它)) return; close()。
  //    iOS WebKit 在菜单内按钮之间搬家焦点时 relatedTarget 是 null（真机实测），守卫越过
  //    return 直接 close()，菜单在 mousedown 与 click 之间被卸载 —— 选项的 click 没有目标、
  //    不发 session/selectModel，表现为「菜单能开、一进二级面板点选项毫无反应」。反代曾因此
  //    把该菜单内部的 focusout 拦在捕获阶段，并随设置页的「浏览器兼容模式」开关一起武装。
  //
  //    上游现已根修：ModelSelect 的根节点在 onMouseDown 里对落在 button 上的事件
  //    preventDefault()（WebKit 因此不再于 click 前搬走焦点，也就不会产生 relatedTarget
  //    为 null 的 focusout）。该修法在 0.2.0-rc.1（控制台的 opencodeMinVersion）及之后所有版本
  //    的产物里都在，注入失去目标，连同 AppConfig.BrowserCompat 开关整体移除 —— 真机实测：
  //    关掉开关后 iPhone 上模型 / 推理等级菜单一切正常。

  // 7. 清理失效的「上次会话」路由
  //
  //    opencode 在地址是站点根时会恢复上次打开的会话（2.1~2.3 写 *last-route，
  //    2.4 起改写到 window.browser.dat:tabs / :tabs.recent / :tabs.info）；会话被删除/换版本后
  //    仍会恢复到旧 ID，页面就停在「找不到此会话」。这里在应用脚本读取这些键之前，用一次
  //    同步 GET 向本机 API 确认会话是否还存在：404 就删掉对应条目（以及当前正停在旧
  //    会话路径时回首页），让 opencode 正常回到会话列表。
  //
  //    只对同源 /session/<id> 且 id 以 ses_ 开头的值发请求，网络失败或非 404 一律不动，
  //    避免把正常会话误清。
  try {
    var lastRouteRe = /(^|[.:_-])last-route$/i;
    var pm = location.pathname.match(/^(.*?\/opencode)(?:\/|$)/);
    var P = pm ? pm[1] : "";
    // 同一 id 只探一次；只有明确的 404 才算失效，网络失败/其他状态一律保留。
    var BAD = {};
    function probeSid(sid) {
      if (!sid || !/^ses_/.test(sid)) return false;
      if (sid in BAD) return BAD[sid];
      var bad = false;
      try {
        var sx = new XMLHttpRequest();
        sx.open("GET", P + "/api/session/" + encodeURIComponent(sid), false);
        sx.setRequestHeader("Accept", "application/json");
        sx.send(null);
        bad = sx.status === 404;
      } catch (_e) { bad = false; }
      BAD[sid] = bad;
      return bad;
    }
    function sidOfPath(u) {
      var m = String(u || "").match(/\/session\/([^\/?#]+)/);
      return m ? decodeURIComponent(m[1]) : "";
    }
    // 7a. 旧版（2.1~2.3）的 *last-route 键
    for (var li = localStorage.length - 1; li >= 0; li--) {
      var lk = localStorage.key(li);
      if (!lk || !lastRouteRe.test(lk)) continue;
      var lv = localStorage.getItem(lk);
      if (!lv) continue;
      var lu;
      try { lu = new URL(lv, location.origin); } catch (_e) { continue; }
      if (lu.origin !== location.origin) continue;
      var sm = lu.pathname.match(/\/session\/([^/]+)\/?$/);
      if (!sm) continue;
      var sid = decodeURIComponent(sm[1]);
      if (!/^ses_/.test(sid)) continue;
      if (probeSid(sid)) {
        localStorage.removeItem(lk);
        console.warn("[opencode-console] cleared stale session route", sid);
      }
    }
    // 7b. 2.4+ 的标签页恢复（window.browser.dat:tabs / :tabs.recent / :tabs.info）
    //
    //    2.4 起不再写 *last-route，改由这组键在启动时把上次打开的会话标签页原样恢复；
    //    只认 7a 的话，会话被删除后仍会被恢复成一张死标签页，页面停在「找不到此会话」。
    //    条目里的 server 是完整的服务器基址（含子路径前缀），跨 origin 的一律不动。
    try {
      var TK = "opencode.window.browser.dat:";
      var tabsRaw = localStorage.getItem(TK + "tabs");
      if (tabsRaw) {
        var tabs = JSON.parse(tabsRaw);
        if (tabs && tabs.length) {
          var kept = [];
          for (var ti = 0; ti < tabs.length; ti++) {
            var tb = tabs[ti], drop = false;
            if (tb && tb.type === "session" && /^ses_/.test(String(tb.sessionId || ""))) {
              var srv = String(tb.server || "");
              if (!srv || srv.indexOf(location.origin) === 0) drop = probeSid(tb.sessionId);
            }
            if (!drop) kept.push(tb);
          }
          if (kept.length !== tabs.length) {
            localStorage.setItem(TK + "tabs", JSON.stringify(kept));
            console.warn("[opencode-console] dropped stale session tabs", tabs.length - kept.length);
          }
        }
      }
      var recentRaw = localStorage.getItem(TK + "tabs.recent");
      if (recentRaw) {
        var rc = JSON.parse(recentRaw);
        var rsid = sidOfPath(rc && rc.key);
        if (rsid && probeSid(rsid)) localStorage.removeItem(TK + "tabs.recent");
      }
      var infoRaw = localStorage.getItem(TK + "tabs.info");
      if (infoRaw) {
        var info = JSON.parse(infoRaw);
        if (info && typeof info === "object") {
          var dirty = false;
          for (var ik in info) {
            if (!Object.prototype.hasOwnProperty.call(info, ik)) continue;
            var isid = sidOfPath(ik);
            if (isid && probeSid(isid)) { delete info[ik]; dirty = true; }
          }
          if (dirty) localStorage.setItem(TK + "tabs.info", JSON.stringify(info));
        }
      }
    } catch (_e) {}
    // 7c. 当前就停在已失效的会话上 → 回首页，别再让应用去拉一个不存在的会话
    var curSid = sidOfPath(location.pathname);
    if (curSid && probeSid(curSid)) {
      console.warn("[opencode-console] current session is gone, back to home", curSid);
      location.replace(P + "/");
      return;
    }
  } catch (_e) {}

  // 调试标记：页面加载后可用 window.__DSH_OPEN_IN_APP_BLOCKED__ 确认 open-in-app 屏蔽生效。
  try { window.__DSH_OPEN_IN_APP_BLOCKED__ = true; } catch (_e) {}
})();`

// absPathAttrRe 匹配 HTML 里的根绝对路径属性值（src="/..."、href='/...' 等）。
// 第 2 组是引号，第 3 组是完整的路径（含开头的斜杠）——整段匹配、整段重写，
// 不再依赖「只匹配到 =" 和斜杠」这种半截匹配再把尾巴留在原文里的写法（那正是
// 1.1.32/1.1.33 白屏的来源：替换串多了一个引号，属性值被截成 `.../opencode/`）。
var absPathAttrRe = regexp.MustCompile(`\b(src|href|action|poster)=(["'])(/[^"']*)`)

// rewriteAbsPaths 给 HTML 里所有根绝对路径属性补上挂载前缀。
// 协议相对地址（//cdn...）与已经被前缀过的值原样保留，保证多次注入也不会叠加。
func rewriteAbsPaths(s, prefix string) string {
	return absPathAttrRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := absPathAttrRe.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		name, quote, val := sub[1], sub[2], sub[3]
		if strings.HasPrefix(val, "//") || val == prefix || strings.HasPrefix(val, prefix+"/") {
			return m
		}
		return name + "=" + quote + prefix + val
	})
}

// opencode 客户端把「服务基址」算成 location.origin + base（base 默认空串）。子路径部署
// （飞牛网关）时必须把这个 base 改成挂载前缀，否则 API/路由都会落在站点根上。
//
// 两个锚点在 2.4.0 / 2.4.1 完全一致，各自只出现一次（实测两个版本逐字相同）：
//
//  1. 基址函数体： .replace(/^\/+|\/+$/g,“);return t?`/${t}`:“}
//     —— 改成带前缀后，currentServerUrl 与路由助手（join/route）会一起生效；
//  2. Vite 预加载助手的资源基址： return`/`+e
//     —— 不改它，所有 modulepreload 都指向 /_assets 根路径，2.4.1 会把预加载失败
//     当成动态 import 失败抛出来，页面直接停在「加载应用程序时发生错误」。
var (
	jsBaseBodyAnchor = []byte(".replace(/^\\/+|\\/+$/g,``);return t?`/${t}`:``}")
	jsPreloadAnchor  = []byte("return`/`+e")
	// 2.2.x 的服务地址构造：`currentServerUrl:FN()}}function FN(){return location.origin}`
	// （2.4 起改成 location.origin + 基址函数，所以这两个锚点互不影响）
	jsServerURLRe = regexp.MustCompile(`currentServerUrl:([A-Za-z_$][A-Za-z0-9_$]*)\(\)`)
	// 2.0.x 的写法：`…,defaultServerUrl:n??t}}function QP(){return location.origin}`
	// （没有 currentServerUrl:FN() 那种形态，所以单独一条锚点）
	// 注意是两个连续的 `}`：正则里写成 `\}\}`；早期误写成 `\\}\\}`（会要求先有一个
	// 字面反斜杠），导致 2.0.x 的服务基址一直没命中、请求全打到站点根。
	jsServerFnRe = regexp.MustCompile(`,defaultServerUrl:([A-Za-z_$][A-Za-z0-9_$]*)\?\?([A-Za-z_$][A-Za-z0-9_$]*)\}\}function ([A-Za-z_$][A-Za-z0-9_$]*)\(\)\{return location\.origin\}`)
	// solid-router 的 location 读取：路由直接吃 window.location.pathname，不认识子路径
	jsPathReadAnchor = []byte("window.location.pathname+window.location.search")
	// 2.0.x 的 API 客户端用 `new URL(t.path, e.baseUrl)` 拼地址。t.path 是根绝对路径
	// （"/api/health"），new URL 的绝对路径会**整段覆盖** baseUrl 里的路径部分 ——
	// 即使把 baseUrl 改成 origin+前缀，请求仍然落回站点根。必须改成字符串拼接，
	// 否则 2.0.x 在子路径下只会发出 /api/health（根），页面停在「加载中」。
	jsSDKURLRe = regexp.MustCompile(`new URL\(([A-Za-z_$][A-Za-z0-9_$]*)\.path,([A-Za-z_$][A-Za-z0-9_$]*)\.baseUrl\)`)
	// 2.0.x 的请求队列（runtime chunk）用 pathname 精确比较来给 SSE 开绿灯：
	//   if(r===`/api/event`)return o(n);
	// 子路径下 r 是 "<前缀>/api/event"，比较不成立，SSE 被当成普通请求塞进队列并加
	// 超时中止 —— 表现是「event stream disconnected」反复重连、界面一直停在加载中。
	// 改成后缀匹配：根挂载与子路径都成立，且不会误伤其它路由。
	jsSSEEventRe = regexp.MustCompile("([A-Za-z_$][A-Za-z0-9_$]*)===`/api/event`")
)

// patchJSBase 把客户端的服务基址与资源基址从「根」改到挂载前缀。只在子路径部署时调用。
// 普通 chunk 两个锚点都没有，原样返回（这也是绝大多数 JS 的路径）。
func patchJSBase(body []byte, prefix string) []byte {
	if prefix == "" {
		return body
	}
	if bytes.Contains(body, jsBaseBodyAnchor) {
		repl := ".replace(/^\\/+|\\/+$/g,``);return t?`" + prefix + "/${t}`:`" + prefix + "`}"
		body = bytes.Replace(body, jsBaseBodyAnchor, []byte(repl), 1)
	}
	if bytes.Contains(body, jsPreloadAnchor) {
		body = bytes.Replace(body, jsPreloadAnchor, []byte("return`"+prefix+"/`+e"), 1)
	}

	// 2.2.x 走的是另一套写法（没有基址函数）：服务地址直接返回 location.origin，
	// 路由直接读 window.location.pathname+search。两者都要补/去前缀，页面才认得子路径。
	// 2.4+ 已经通过基址函数统一处理，这里不能再动，否则前缀会被剥两次。
	if !bytes.Contains(body, jsBaseBodyAnchor) {
		if m := jsServerURLRe.FindSubmatch(body); m != nil {
			fn := string(m[1])
			oldFn := "function " + fn + "(){return location.origin}"
			if bytes.Contains(body, []byte(oldFn)) {
				newFn := "function " + fn + "(){return location.origin+" + strconv.Quote(prefix) + "}"
				body = bytes.Replace(body, []byte(oldFn), []byte(newFn), 1)
			}
		}
		// 2.0.x：服务地址取自 `function FN(){return location.origin}`（紧跟 defaultServerUrl），
		// 没有这一条，请求会打到站点根（/health、/event 全 404）。
		if m := jsServerFnRe.FindSubmatch(body); m != nil {
			fn := string(m[3])
			oldFn := "function " + fn + "(){return location.origin}"
			if bytes.Contains(body, []byte(oldFn)) {
				newFn := "function " + fn + "(){return location.origin+" + strconv.Quote(prefix) + "}"
				body = bytes.Replace(body, []byte(oldFn), []byte(newFn), 1)
			}
		}
		if bytes.Contains(body, jsPathReadAnchor) {
			repl := "(function(){var p=window.location.pathname;if(p===" + strconv.Quote(prefix) +
				"||p.indexOf(" + strconv.Quote(prefix+"/") + ")===0)p=p.slice(" + strconv.Itoa(len(prefix)) +
				")||\"/\";return p+window.location.search})()"
			body = bytes.Replace(body, jsPathReadAnchor, []byte(repl), 1)
		}
		// 2.0.x / 2.2.x 的 API 客户端：new URL(path, baseUrl)。path 是根绝对路径，
		// URL 构造会把 baseUrl 的路径整段丢掉，请求仍打到站点根。改成显式拼接。
		body = jsSDKURLRe.ReplaceAllFunc(body, func(m []byte) []byte {
			sub := jsSDKURLRe.FindSubmatch(m)
			if len(sub) < 3 {
				return m
			}
			pathVar, baseVar := string(sub[1]), string(sub[2])
			// 注意：两个变量都必须保留成员访问（.path / .baseUrl）。
			// 早期实现漏掉了它们，生成 `String(t)` —— 对象转字符串得到 "[object Object]"，
			// URL 直接失效，浏览器连一个 API 请求都不会发出。
			return []byte("new URL(String(" + baseVar + ".baseUrl).replace(/\\/$/,\"\")+\"/\"+String(" + pathVar + ".path).replace(/^\\/+/,\"\"))")
		})
		// 2.0.x 的 SSE 识别：pathname 精确比较改成后缀匹配，子路径下才不会把事件流
		// 当普通请求塞进队列（那会立刻超时中止，界面永远停在「加载中」）。
		body = jsSSEEventRe.ReplaceAllFunc(body, func(m []byte) []byte {
			sub := jsSSEEventRe.FindSubmatch(m)
			if len(sub) < 2 {
				return m
			}
			return []byte("String(" + string(sub[1]) + ").endsWith(\"/api/event\")")
		})
	}
	return body
}

// prefixShim 是子路径部署时注入的兜底脚本：把同源绝对地址补上挂载前缀，
// 并屏蔽根作用域的 Service Worker（它会接管整个飞牛域名，且预缓存清单全是 /_assets 绝对路径）。
// 主路径由 HTML/JS 改写负责，这里只兜底运行时拼出来的地址。
func prefixShim(prefix string) string {
	if prefix == "" {
		return ""
	}
	p := strconv.Quote(prefix)
	// P = 浏览器可见的 opencode 前缀；A = 控制台 base（去掉末尾的 /opencode），自检结果
	// 就 POST 到 A + /api/logs/client —— 出问题的那个浏览器里发生的事，直接落进控制台日志。
	return `<script>(function(){var P=` + p + `,A=P.replace(/\/opencode$/,"");
var Q=[],SEEN={},BUSY=false;
function short(u){try{var s=String(u);var i=s.indexOf("://");if(i>0){var j=s.indexOf("/",i+3);s=j>0?s.slice(j):"/";}return s.length>150?s.slice(0,150)+"…":s;}catch(e){return ""}}
// rep(k,s)：k 是**分类**，同时决定这条日志的等级（2.3.12）。
// 之前所有前端上报都按 INFO 落盘，「网络层失败」和「页面已加载」一个颜色，
// 日志页里看不出哪里出了错。分类与等级的对应：
//
//	net  网络层失败（Failed to fetch / xhr error / SSE 断开） → ERROR
//	js   前端异常与请求构造失败                            → ERROR
//	http 上游返回 4xx/5xx                                 → WARN
//	body 请求体读不出或重建失败                            → WARN
//	probe 对照请求结果                                    → INFO
//	env  环境（origin / UA / 网络类型）                    → INFO
//	nav  路由改写、跨源未改写                              → INFO
//	doc  动态插入的 link/script                           → INFO
function rep(k,s){try{var key=k+"|"+s;if(SEEN[key])return;SEEN[key]=1;
var lv=(k==="net"||k==="js")?"error":((k==="http"||k==="body")?"warn":"info");
Q.push({l:lv,c:k,m:s});if(Q.length>30)Q.shift();}catch(e){}}
// loc 与 short 的区别：loc 保留 origin。经飞牛网关 / FN Connect 访问时，同一份日志里
// 既有局域网 IP 也有公网域名，只记路径就分不清请求打到了哪里（Failed to fetch 最需要
// 知道的恰恰是「这个地址在手机上通不通」）。
function loc(u){try{var x=new URL(String(u),location.href);return x.origin+short(x.pathname+x.search);}catch(e){return short(u)}}
// rtim 读 Resource Timing：浏览器把请求发出去了没有、耗时多少、有没有拿到状态码。
function rtim(u){try{var xs=performance.getEntriesByType("resource");for(var k=xs.length-1;k>=0;k--){var e=xs[k];if(e.name===String(u)){return " rt="+Math.round(e.duration)+"ms sz="+(e.transferSize||0)+(e.responseStatus?" st="+e.responseStatus:"")}}}catch(e){}return ""}
// probeOnce 在第一次网络层失败时跑一组对照请求，把「哪种请求在这个设备上能通」钉死：
// 控制台自己的 POST（不经反代）、opencode 的 GET、opencode 的 POST（字符串 URL）、
// opencode 的 POST（Request 克隆，走 2.3.10 的 new Request 分支）。只在页面生命周期内跑一次。
var PROBED=false;
function probeOnce(){if(PROBED)return;PROBED=true;
function t(n,u,init){return fetch(u,init).then(function(r){return n+"="+r.status+"("+(r.headers.get("content-type")||"-")+")";},function(e){return n+"=失败 "+((e&&e.name)||"")+":"+((e&&e.message)||e);}).then(function(s){rep("probe","probe "+s+" "+loc((typeof u==="string"?u:((u&&u.url)||""))));});}
t("POST日志",A+"/api/logs/client",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({lines:["probe"]})});
t("GET项目",P+"/api/project",{method:"GET"});
t("POST刷新",P+"/api/worktree/refresh",{method:"POST",headers:{"Content-Type":"application/json"},body:"{}"});
try{var rq=new Request(P+"/api/worktree/refresh",{method:"POST",headers:{"Content-Type":"application/json"},body:"{}"});t("POST刷新R",rq);}catch(e){rep("body","probe 构造Request失败 "+((e&&e.message)||e));}
}
function flush(){if(BUSY||!Q.length)return;BUSY=true;var b=Q.splice(0,Q.length);
try{fetch(A+"/api/logs/client",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({entries:b}),keepalive:true}).then(function(){BUSY=false;},function(){var r=Q;Q=b.concat(r);if(Q.length>30)Q=Q.slice(-30);BUSY=false;});}catch(e){Q=b.concat(Q);BUSY=false;}}
setInterval(flush,4000);
// 手机 WebView 里页面经常是被直接切走/杀掉的，4 秒的定时器等不到：离开前补一次，
// keepalive 保证请求能在页面销毁后继续发完。否则「最后一刻才失败」的那几条正好丢。
try{window.addEventListener("pagehide",flush);document.addEventListener("visibilitychange",function(){if(document.visibilityState==="hidden")flush();});}catch(e){}
rep("env","opencode 页面 "+short(location.href)+" · UA "+String(navigator.userAgent).slice(0,110));
rep("env","环境 origin="+location.origin+" base="+document.baseURI+" secure="+(window.isSecureContext?1:0)+" conn="+((navigator.connection&&navigator.connection.effectiveType)||"-")+" lang="+(navigator.language||"-"));
function fix(u){if(u&&typeof u==="object"&&typeof u.href==="string")u=u.href;if(typeof u!=="string")return u;try{var x=new URL(u,location.href);
if(x.origin!==location.origin){rep("nav","跨源未改写 "+loc(u));return u;}var p=x.pathname;
if(p===P||p.indexOf(P+"/")===0)return u;if(p.indexOf("/app/")===0)return u;
x.pathname=P+p;return x.href;}catch(e){return u}}
// DOM 属性直写兜底（opencode 2.4.4）：模板会把 /_assets/... 直接 setAttribute 到
// <use href> / <img src> 上。这类请求不经过 fetch/XHR，也不经过下面只观察新增
// <link>/<script> 的 MutationObserver，浏览器按站点根请求就会 404。只改资源类属性，
// 且只改单个 / 开头的同源路径；fix 会跳过已带前缀、/app/ 与跨源地址。
var RES_ATTR={src:1,href:1,"xlink:href":1,poster:1};
function fixAttr(el,n,v){var k=String(n).toLowerCase();if(typeof v!=="string"||v.charAt(0)!=="/"||v.charAt(1)==="/")return v;
if(v.indexOf("/open-in-app")===0)return v;
if(k==="srcset"||k==="imagesrcset"){return v.split(",").map(function(x){var b=x.trim().split(/\s+/);if(b[0]&&b[0].charAt(0)==="/"&&b[0].charAt(1)!=="/")b[0]=fix(b[0]);return b.join(" ");}).join(", ");}
if(RES_ATTR[k]===1){
// href 也用于 <a> 的站内路由，交给 history/router 处理，不能在这里补前缀；
// 只改真正加载资源的 <use>/<link>/<image>。
if(k==="href"||k==="xlink:href"){var tag=el&&el.tagName?String(el.tagName).toUpperCase():"";if(tag!=="USE"&&tag!=="LINK"&&tag!=="IMAGE")return v;}
return fix(v);}return v;}
try{var sa=Element.prototype.setAttribute;Element.prototype.setAttribute=function(n,v){return sa.call(this,n,fixAttr(this,n,v));};}catch(e){}
try{var sans=Element.prototype.setAttributeNS;if(sans)Element.prototype.setAttributeNS=function(ns,n,v){return sans.call(this,ns,n,fixAttr(this,n,v));};}catch(e){}
try{if(typeof HTMLImageElement!=="undefined"){var isd=Object.getOwnPropertyDescriptor(HTMLImageElement.prototype,"src");
if(isd&&isd.set)Object.defineProperty(HTMLImageElement.prototype,"src",{configurable:true,get:isd.get,set:function(v){isd.set.call(this,fix(v));}});}}catch(e){}
// bbody 把 Request 上的流式 body 读成字节（2.3.12）。
// 为什么必须这么做：new Request(url, 原Request) 是「tee 分叉」—— 原对象的 body 流
// 一分为二，发出去的那一路在旧版 WebView / 内存紧张时会被取消（浏览器报
// Failed to fetch），另一路被 GC 掉时又可能发出空 body（上游回 400 Expected object）。
// 读成字节后只剩一个数组、长度确定（有 Content-Length），不再有流、不再有竞态。
// 克隆读：读的是副本，原 Request 仍然可用（读失败时按原样转发）。
function bbody(rq){try{if(rq.bodyUsed)return Promise.resolve(null);return rq.clone().arrayBuffer().then(function(b){return b;},function(){return null;});}catch(e){return Promise.resolve(null);}}
// rebuild 用字节重建请求：保留原方法/头/信用档位，只把 body 换成定长字节。
function rebuild(rq,b){try{return new Request(rq.url,{method:rq.method,headers:rq.headers,body:b,mode:rq.mode,credentials:rq.credentials,cache:rq.cache,redirect:rq.redirect,referrer:rq.referrer,integrity:rq.integrity,keepalive:rq.keepalive,signal:rq.signal});}catch(e){return null;}}
var f=window.fetch;if(f){window.fetch=function(i,init){
// URL 对象也当字符串处理（老版本会 fetch(new URL("/health", location.origin))，
// 只判断 typeof==="string" 会漏掉，请求就打到站点根去了）
var src=(i&&typeof i==="object"&&typeof i.href==="string")?i.href:(typeof i==="string"?i:(i&&i.url)||""),p=fix(src),t0=Date.now(),dsc="",pr;
try{
if(typeof i==="string"||(i&&typeof i==="object"&&typeof i.href==="string"&&!i.method)){dsc=String((init&&init.method)||"GET").toUpperCase()+" 字符串";pr=f.call(this,p,init);}
// 传进来的是 Request（opencode 2.4.x 的调度器就是这样）：不能逐字段重建（会丢 body，
// 2.3.10 修过），也不能直接把流再克隆一次（tee 分叉会空 body / 连接中断，2.3.12 修）。
// 先把 body 读成字节，再用定长字节重建，然后发出。
else if(i&&i.url){
var rq=new Request(p,i),m=String(rq.method||"GET").toUpperCase(),ct=rq.headers.get("content-type")||"-",ka=rq.keepalive?1:0;
dsc=m+" 请求对象 ct="+ct+" ka="+ka;
// 超大 body（>16MB，比如整段文件内容）不缓冲：手机内存有限，读成一整块反而更危险。
// 这条分支只是退回 2.3.10 的克隆行为，不常见。
if(m==="GET"||m==="HEAD"||!rq.body){pr=f.call(this,rq,init);}
else if((parseInt(rq.headers.get("content-length")||"0",10)||0)>16777216){rep("body","body 超过 16MB，按原样转发 "+short(p));pr=f.call(this,rq,init);}
else{var self=this;pr=bbody(rq).then(function(b){
if(b===null){rep("body","body 读不出（流已被使用），按原样转发 "+short(p));return f.call(self,rq,init);}
var n=rebuild(rq,b);
if(!n){rep("body","body 重建失败，按原样转发 "+short(p));return f.call(self,rq,init);}
dsc+=" body=字节:"+b.byteLength;return f.call(self,n,init);});}
}
else{dsc=String((init&&init.method)||"GET").toUpperCase()+" 原始";pr=f.call(this,i,init);}
}catch(e){rep("js","fetch 抛出 "+((e&&e.name)||"")+":"+((e&&e.message)||e)+" "+short(src));throw e;}
return pr.then(function(r){
if(r&&r.status>=400){rep("http","fetch "+r.status+" "+loc(r.url||p)+" ["+dsc+"]");
// 会话已被删除，但浏览器还记着「上次打开的会话」：PWA 的 last-route 与 2.4 的
// tabs 键只要还在，下次进 opencode 就会继续 GET 这个会话拿 404，文件树还会去列
// 旧会话的目录（例如 Windows 时代的 D:/... 或把网关前缀 /app/... 当目录）。
// 这里在 404 现场清掉指向这个 ses_ 的条目，下一次加载不再复现。
try{var su=new URL(r.url||p,location.href);
if(/\/api\/session\/ses_[A-Za-z0-9]+$/.test(su.pathname)){
var bad=su.pathname.split("/").pop(),TK="opencode.window.browser.dat:";
try{localStorage.removeItem("opencode.pwa.last-route");}catch(e){}
try{var tabs=JSON.parse(localStorage.getItem(TK+"tabs")||"[]");
if(tabs&&tabs.length){var kept=tabs.filter(function(t){return !(t&&t.type==="session"&&t.sessionId===bad);});
if(kept.length!==tabs.length)localStorage.setItem(TK+"tabs",JSON.stringify(kept));}}catch(e){}
try{var rc=JSON.parse(localStorage.getItem(TK+"tabs.recent")||"null");
if(rc&&String(rc.key||"").indexOf(bad)>=0)localStorage.removeItem(TK+"tabs.recent");}catch(e){}
rep("nav","清理失效会话 "+bad);
}}catch(e){}
}
return r;},
function(e){
// 一行说清五个问题：什么错、什么请求、body 多大（字节还是流）、打了多久、设备状态。
rep("net","fetch 失败 "+((e&&e.name)||"")+": "+((e&&e.message)||e)+" · "+dsc+" · url="+loc(src)+" elapsed="+(Date.now()-t0)+"ms net="+(navigator.onLine===false?"offline":"online")+" vis="+(document.visibilityState||"-")+rtim(p));
probeOnce();throw e;});};}
var xo=XMLHttpRequest.prototype.open;XMLHttpRequest.prototype.open=function(m,u){
var a=Array.prototype.slice.call(arguments),np=fix(u);a[1]=np;
try{this.addEventListener("load",function(){if(this.status>=400&&String(np).indexOf("/api/")>=0)rep("http","xhr "+this.status+" "+loc(np));});
this.addEventListener("error",function(){rep("net","xhr 网络失败 "+m+" "+loc(np)+" net="+(navigator.onLine===false?"offline":"online"));probeOnce();});}catch(e){}
return xo.apply(this,a);};
var ES=window.EventSource;if(ES){var E2=function(u,c){var es=new ES(fix(u),c),t0=Date.now(),opened=false;
try{es.addEventListener("open",function(){opened=true});
es.addEventListener("error",function(){if(es.readyState===2)rep("net","SSE 断开 "+loc(u)+"（"+(opened?"建立后":"未建立")+" "+(Date.now()-t0)+"ms）");});}catch(e){}
return es;};E2.prototype=ES.prototype;window.EventSource=E2;}
var WS=window.WebSocket;if(WS){var W2=function(u,c){return new WS(fix(u),c)};W2.prototype=WS.prototype;window.WebSocket=W2;}
// opencode 2.4.4 的 markdown 预览用 new Worker(new URL("/_assets/markdown.worker-...js", import.meta.url))
// 创建 Worker。Worker 不经过 fetch/XHR，URL 也不会继承当前路由前缀；不补前缀时
// 浏览器请求站点根，网关返回控制台 HTML，Worker 会因 MIME 不对一直 pending/失败。
try{["Worker","SharedWorker"].forEach(function(k){var C=window[k];if(!C)return;
var F=function(u,o){return new C(fix(u),o)};F.prototype=C.prototype;window[k]=F;});}catch(e){}
["pushState","replaceState"].forEach(function(k){var o=history[k];history[k]=function(s,t,u){
if(typeof u==="string")u=fix(u);return o.call(this,s,t,u);};});
// opencode 的「弹出设置」用 window.open("/settings?server=...") 打开新窗口。
// 新窗口不会继承当前页面的路由前缀，必须在这里补上，否则会落到网关根路径 404。
// 外链由 fix 原样返回，不影响 openExternal。
try{var wo=window.open;if(wo)window.open=function(u,n,f){return wo.call(window,fix(u),n,f);};}catch(e){}
// 老版本（2.0.x）会由 JS 动态插 <link rel=stylesheet>/<script src>，这些绝对路径
// 不经过 fetch/XHR 包装，看住 DOM 插入再补前缀，否则路由级 CSS 会整片 404。
try{new MutationObserver(function(ms){ms.forEach(function(m){Array.prototype.forEach.call(m.addedNodes,function(n){
if(!n||n.nodeType!==1)return;var tag=n.tagName;
if(tag==="LINK"){var h=n.getAttribute("href");if(h&&h.charAt(0)==="/"&&h.indexOf("//")!==0)n.setAttribute("href",fix(h));}
else if(tag==="SCRIPT"){var sr=n.getAttribute("src");if(sr&&sr.charAt(0)==="/"&&sr.indexOf("//")!==0)n.setAttribute("src",fix(sr));}
});});}).observe(document.documentElement,{childList:true,subtree:true});}catch(e){}
window.addEventListener("error",function(e){rep("js","JS 错误 "+((e&&e.message)||"")+" @"+short((e&&e.filename)||"")+":"+((e&&e.lineno)||0));});
window.addEventListener("unhandledrejection",function(e){var r=e&&e.reason;rep("js","未处理拒绝 "+((r&&r.name)||"")+":"+((r&&r.message)||String(r)));});
try{if(navigator.serviceWorker){var fs={scope:P+"/",active:null,installing:null,waiting:null,update:function(){return Promise.resolve()},unregister:function(){return Promise.resolve(!0)},addEventListener:function(){},removeEventListener:function(){}};navigator.serviceWorker.register=function(){return Promise.resolve(fs)};try{Object.defineProperty(navigator.serviceWorker,"ready",{value:Promise.resolve(fs)})}catch(e){};try{Object.defineProperty(navigator.serviceWorker,"controller",{value:null})}catch(e){}}}catch(e){}
})();</script>`
}

// relaxCSPForInjectedScripts 把反代注入的两段内联脚本登记进 CSP 的 script-src。
//
// opencode 2.0.x / 2.2.x 的服务端给 index 文档带一段很严的 CSP：
//
//	script-src 'self' 'wasm-unsafe-eval' 'sha256-<它自己的内联主题脚本>'
//
// 我们往 <head> 里插的 bootstrapScript 与 prefixShim 都是内联脚本，浏览器按
// CSP 直接拒绝执行（控制台可见 "Executing inline script violates ..."）。结果是
// 页面骨架能出来、但所有运行时地址改写与 SW 屏蔽全部失效 —— 看起来像网关改写
// 没生效，实际是被 CSP 拦掉了。
//
// 处理方式：只**追加**哈希，不改动原有策略（不放宽 unsafe-inline，也不删指令），
// 安全性等价于「多信任两段我们自己注入的、内容固定的脚本」。
func relaxCSPForInjectedScripts(csp, prefix string) string {
	if csp == "" {
		return csp
	}
	// 注入内容与 injectIntoHTML 必须逐字一致：CSP 哈希是对脚本**内容**做的。
	shim := prefixShim(prefix)
	inner := shim
	if i := strings.Index(inner, ">"); i >= 0 {
		inner = inner[i+1:]
	}
	inner = strings.TrimSuffix(inner, "</script>")
	adds := []string{"'sha256-" + hashSHA256Base64([]byte(bootstrapScript)) + "'", "'sha256-" + hashSHA256Base64([]byte(inner)) + "'"}

	out := csp
	for _, h := range adds {
		if strings.Contains(out, h) {
			continue
		}
		idx := strings.Index(out, "script-src")
		if idx < 0 {
			// 没有 script-src 指令时补一条（放在最前面，其余指令原样保留）。
			out = "script-src 'self' " + h + "; " + out
			continue
		}
		// 找到该指令的结束位置（下一个分号或字符串末尾），在结束前插入。
		end := strings.Index(out[idx:], ";")
		if end < 0 {
			out = out + " " + h
		} else {
			out = out[:idx+end] + " " + h + out[idx+end:]
		}
	}
	return out
}

// hashSHA256Base64 是 CSP 内联脚本哈希的编码形式（sha256 原文的 base64）。
func hashSHA256Base64(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// injectIntoHTML 把引导脚本注入 opencode 的 index 文档，并在子路径部署时改写绝对路径。
// prefix 为空（TCP 端口根挂载）时原样注入；非空（飞牛网关子路径）时：
//   - src/href/action/poster 的根绝对路径补回前缀；
//   - 内联样式里的 url(/...) 补回前缀；
//   - 追加 prefixShim 兜底运行时地址。
func injectIntoHTML(body []byte, prefix string) []byte {
	inject := "<style>[data-slot=\"settings.action\"] { display:none !important; }</style>" +
		"<script>" + bootstrapScript + "</script>" + prefixShim(prefix)
	s := string(body)
	if prefix != "" {
		s = rewriteAbsPaths(s, prefix)
		s = strings.ReplaceAll(s, "url(/", "url("+prefix+"/")
	}
	idx := strings.Index(strings.ToLower(s), "<head")
	if idx != -1 {
		ci := strings.Index(s[idx:], ">")
		if ci != -1 {
			pos := idx + ci + 1
			return []byte(s[:pos] + inject + s[pos:])
		}
	}
	return []byte(inject + s)
}

// 转发路径上不再改写 JS 产物，这里保留一段来龙去脉，避免以后有人重新发明。
//
// 历史：opencode 客户端 bundle 里曾有一处只适配 V8 的原生函数格式判断
//
//	Function.prototype.toString.call(constructor) === `function ${name}() { [native code] }`
//
// SpiderMonkey（Firefox / Zen）与 JavaScriptCore（Safari / WebKit）把原生函数源码格式化为
// 多行，精确比较恒为 false → isIntrinsicObjectPrototype 对普通对象返回 false →
// snapshotJsonValue 返回 undefined → 客户端 assistant-stream 校验抛
// TypeError("Assistant stream raw chunk must be a lossless JSON object")，界面停在
// 「载入历史…」。反代曾把该比较替换成「运行时按 window.__DSH_BROWSER_COMPAT__ 折叠空白」
// 的等价表达式（替换结果与开关状态无关，因此对 immutable 缓存安全）。
//
// 移除原因（0.2.1-alpha.5 起核对）：**上游已自行修掉这处判断**，客户端产物现在写成引擎
// 无关的形式
//
//	Function.prototype.toString.call(constructor) === Function.prototype.toString.call(name === "Array" ? Array : Object)
//
// （见 opencode-api-session-controller / opencode-experimental-session-inspector 的 client.js）。
// 原锚点在 0.2.x 的客户端产物里零命中（0.2.0-rc.2 / 0.2.1-alpha.4 / 0.2.1-alpha.5 实测均无，
// 带该字面量的只剩服务端产物），而改写以「锚点未命中即原样返回」为前提，于是长期静默空转
// —— 留着只会让人误以为「浏览器兼容模式」还在替某个引擎打补丁。
//
// 现在反代注入的只剩 open-in-app 屏蔽等与引擎无关的引导脚本（bootstrapScript）—— 没有任何
// 按引擎分支的兼容改写，也没有开关状态参与。将来若真要再改写 bundle 字节，先复核它的缓存
// 语义（bundle 带一年期 immutable，开关状态只能放在每次回源的 HTML 里）。

// waitingPageHTML 是反代在「opencode 尚未就绪」时对外提供的等待页。
//
// 反代从控制台启动的第一刻就在监听（早于 opencode 启动），所以本页承担了原来完全
// 缺失的那段体验：页面样式与登录页一致（见 loginPageHTML）、中英文并列显示，
// 并新增两项行为：
//   - 轮询 /_ready 拿到真实状态（__WAIT_STATE__ 由服务端首次注入）。启动过程
//     （starting/auth/deps）只显示一句话「正在等待 OpenCode 服务就绪」——
//     换取凭据、安装 node-pty 都是内部细节，不对外展示；只有需要用户动手的状态
//     （已停止 / 启动失败 / 未自动启动 / 拿不到 opencode 访问凭据）才分别给出指引。
//     旧版不看状态、10 秒后无条件报「启动失败」，属误报；
//   - 一旦 /_ready 报告就绪立即 location.replace 跳转，不再靠整页刷新撞时机。
//
// 无 JS（或轮询被中间层拦掉）时仍有兜底：serveWaitingPage 会带上 10 秒的
// <meta refresh>，整页重载同样会重新判定能否放行。
const waitingPageHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="theme-color" content="#FAFAFA">
<title>正在等待 OpenCode 服务就绪</title>
<style>
  :root{
    --brand:#6366F1;
    --brand-soft:rgba(99,102,241,.12);
    --bg:#FAFAFA;
    --surface:#FFFFFF;
    --line:#E8E8EC;
    --ink:#0A0A0A;
    --ink-soft:#6B6B6B;
    --ink-faint:#9C9C9C;
    --shadow:0 2px 10px rgba(0,0,0,.04);
    --err-bg:rgba(239,68,68,.08);
    --err-border:rgba(239,68,68,.35);
    --err-color:#dc2626;
    --warn-bg:rgba(217,119,6,.08);
    --warn-border:rgba(217,119,6,.3);
    --warn-color:#b45309;
  }
  @media (prefers-color-scheme: dark) {
    :root {
      --bg:#0B0B0F;
      --surface:#111115;
      --line:#2A2A32;
      --ink:#EDEDF0;
      --ink-soft:#A6A6AD;
      --ink-faint:#8A8A92;
      --shadow:0 2px 10px rgba(0,0,0,.5);
      --err-bg:rgba(248,113,113,.12);
      --err-border:rgba(248,113,113,.35);
      --err-color:#f87171;
      --warn-bg:rgba(251,191,36,.1);
      --warn-border:rgba(251,191,36,.3);
      --warn-color:#fbbf24;
    }
  }
  *{box-sizing:border-box}
  html,body{height:100%}
  body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;
    font-family:system-ui,-apple-system,'Segoe UI',Roboto,
      'PingFang SC','Microsoft YaHei','Noto Sans CJK SC',sans-serif;
    background:var(--bg);color:var(--ink);-webkit-font-smoothing:antialiased;
    padding:24px}
  .wrap{width:100%;max-width:400px}
  .card{background:var(--surface);border:1px solid var(--line);border-radius:12px;
    padding:40px 32px;box-shadow:var(--shadow);overflow:hidden;text-align:center}
  .spinner{width:36px;height:36px;margin:0 auto 20px;border-radius:50%;
    border:3px solid var(--brand-soft);border-top-color:var(--brand);
    animation:spin 1s linear infinite}
  @keyframes spin{to{transform:rotate(360deg)}}
  h1{margin:0 0 8px;font-size:22px;font-weight:600;
    font-family:system-ui,-apple-system,'Segoe UI',Roboto,'PingFang SC','Microsoft YaHei',sans-serif;
    letter-spacing:-.02em;color:var(--ink)}
  .sub{margin:0;font-size:13px;color:var(--ink-soft);line-height:1.6}
  .sub .en{display:block;color:var(--ink-faint);margin-top:4px}
  .err{display:none;margin-top:20px;padding:10px 12px;background:var(--err-bg);
    border:1px solid var(--err-border);border-radius:6px;font-size:13px;
    color:var(--err-color);text-align:left;line-height:1.6;word-break:break-word}
  .hint{display:none;margin-top:16px;padding:10px 12px;background:var(--warn-bg);
    border:1px solid var(--warn-border);border-radius:6px;font-size:13px;
    color:var(--warn-color);text-align:left;line-height:1.6;word-break:break-word}
  .hint .en{display:block;opacity:.85;margin-top:4px}
</style></head><body><div class="wrap">
  <div class="card">
    <div class="spinner" id="spinner"></div>
    <h1 id="title">正在等待 OpenCode 服务就绪 / Waiting for the OpenCode service to be ready</h1>
    <p class="sub" id="sub">服务就绪后本页会自动跳转，请稍候…
      <span class="en">This page jumps automatically once the service is ready.</span>
    </p>
    <div class="err" id="detail" style="white-space:pre-line"></div>
    <div class="hint" id="hint">
      已等待 <b id="elapsed">0</b> 秒仍未就绪。若长时间没有进展，请到控制台查看日志。
      <span class="en">Still not ready after <b id="elapsed-en">0</b>s. Check the console
        logs if this persists.</span>
    </div>
  </div>
</div>
<script>
window.__DSH_WAIT__=__WAIT_STATE__;
(function(){
  // HINT_AFTER：等待超过这个时长才给出「可能需要排查」的黄色提示（旧版固定在
  // 10 秒后就报「启动失败」，属于误报）。
  // READY 由服务端按挂载前缀注入（根挂载为 "/_ready"，子路径挂载为
  // "/app/OpenCode/opencode/_ready"）。这里必须是绝对路径：相对路径会随当前 URL 的
  // 目录层级漂移（如 /app/OpenCode/opencode/a/b 下会解析成 /app/OpenCode/opencode/a/_ready）。
  var READY=__READY_URL__, POLL=1500, HINT_AFTER=30000;
  // 启动过程（starting/auth/deps）对用户是同一件事——等服务就绪，内部细节
  // （依赖准备、凭据落定之类）不对外展示；下面几个阶段是「需要用户动手」的状态，
  // 才分别给出指引。
  var WAITING=['正在等待 OpenCode 服务就绪',
    'Waiting for the OpenCode service to be ready',
    '服务就绪后本页会自动跳转，请稍候。',
    'This page jumps automatically once the service is ready.'];
  var TEXT={
    starting:WAITING, auth:WAITING, deps:WAITING,
    stopped:['opencode 服务已停止','The opencode service is stopped',
      '可在控制台「概览」页重新启动 opencode 服务，启动后本页会自动跳转。',
      'Restart opencode from the console overview page; this page jumps once it is up.'],
    failed:['opencode 服务启动失败','Failed to start the opencode service',
      '请检查控制台日志。',
      'Check the console logs.'],
    disabled:['未自动启动 opencode 服务','opencode auto-start is disabled',
      '控制台以 OPENCODE_AUTOSTART=0 启动；请在控制台「概览」页手动启动 opencode。',
      'The console started with OPENCODE_AUTOSTART=0; start opencode from the console overview page.'],
    'not-installed':['尚未安装 opencode 服务','The opencode service is not installed',
      '请先在控制台「概览」页的版本列表里下载一个 opencode 版本，然后点「切换」启动它。',
      'Download a opencode version from the console overview page, then switch to it.'],
    'auth-failed':['无法获取 opencode 访问凭据','Could not obtain opencode access credentials',
      '控制台正在后台自动重试；若长时间未恢复，请在控制台「概览」页重启 opencode 服务。',
      'The console keeps retrying in the background. If this persists, restart opencode from the console overview page.'],
    ready:['服务已就绪，正在跳转…','Ready, redirecting…',
      '正在进入 opencode 界面。','Entering the opencode interface.']
  };
  var titleEl=document.getElementById('title');
  var subEl=document.getElementById('sub');
  var detailEl=document.getElementById('detail');
  var hintEl=document.getElementById('hint');
  var spinnerEl=document.getElementById('spinner');
  var elapsedEl=document.getElementById('elapsed');
  var elapsedEnEl=document.getElementById('elapsed-en');

  // 等待起点只按**本次页面加载**算。早先把时间戳存进 sessionStorage 跨重载保留，结果
  // 服务停掉之后这个值永远不重置：重新打开页面会显示「已等待 3668 秒」这种和真实情况
  // 无关的数字（清浏览器缓存才恢复）。现在不落盘，并在非等待阶段整行隐藏。
  var phase='', start=Date.now();
  var WAITING_PHASES={starting:1,auth:1,deps:1};
  function isWaitingPhase(p){ return !p||WAITING_PHASES[p]===1; }

  function render(s){
    var next=(s&&s.phase)||'starting';
    // 从「已停止 / 启动失败」回到等待（用户刚在控制台点了启动）：重新开始计时，
    // 不要接着上一次的秒数往下走。
    if(isWaitingPhase(next)&&!isWaitingPhase(phase)) start=Date.now();
    phase=next;
    var t=TEXT[(s&&s.phase)||'starting']||TEXT.starting;
    titleEl.textContent=t[0]+' / '+t[1];
    subEl.innerHTML=t[2]+'<span class="en">'+t[3]+'</span>';
    var broken=s&&(s.phase==='failed'||s.phase==='stopped'||s.phase==='disabled'||s.phase==='not-installed'||s.phase==='auth-failed');
    spinnerEl.style.display=broken?'none':'';
    // 「已等待 N 秒」只对「正在启动」有意义。服务已停止时这句话既没用又误导
    // （用户看到的只是从上次打开页面开始累加的数字），直接隐藏。
    if(!isWaitingPhase(phase)) hintEl.style.display='none';
    // failed / not-installed 的 detail 都要显示：前者是启动失败原因，后者是
    // 「该去哪里装版本」的指引（后端下发的是本地化后的安装目录路径）。
    if(s&&(s.phase==='failed'||s.phase==='not-installed')&&s.detail){ detailEl.textContent=s.detail; detailEl.style.display='block'; }
    else { detailEl.style.display='none'; }
  }

  function tickElapsed(){
    if(!isWaitingPhase(phase)){ hintEl.style.display='none'; return; }
    var secs=Math.max(0,Math.round((Date.now()-start)/1000));
    elapsedEl.textContent=secs;
    elapsedEnEl.textContent=secs;
    hintEl.style.display=secs*1000>=HINT_AFTER?'block':'none';
  }
  setInterval(tickElapsed,1000);
  tickElapsed();

  var busy=false, jumped=false;
  function poll(){
    if(busy||jumped) return;
    busy=true;
    fetch(READY,{cache:'no-store',headers:{'Accept':'application/json'}})
      .then(function(res){
        // 被重定向（登录失效）或非 200：交给整页重载去走登录流程。
        if(res.redirected||!res.ok) throw new Error('not ready');
        return res.json();
      })
      .then(function(s){
        busy=false;
        if(s&&s.ready){
          jumped=true;
          render({phase:'ready'});
          // 本次等待结束。起点不再持久化（见脚本开头），这里只把这一行藏起来即可。
          hintEl.style.display='none';
          location.replace(location.href);
          return;
        }
        render(s||{});
        setTimeout(poll,POLL);
      })
      .catch(function(){
        busy=false;
        setTimeout(function(){ location.reload(); },POLL);
      });
  }
  render(window.__DSH_WAIT__);
  poll();
})();
</script>
</body></html>`

// waitingPageHTMLFor 把当前阶段与就绪轮询地址注入页面脚本。detail 是任意错误
// 文本、mount 前缀来自环境变量，二者都用 JSON 编码注入（encoding/json 默认转义
// < > & 为 \u003c 等），既不会截断脚本，也不会让它们变成可执行标记。
func waitingPageHTMLFor(st proxyState, mount proxyMount) string {
	raw, err := json.Marshal(st)
	if err != nil {
		raw = []byte(`{"phase":"starting"}`)
	}
	ready, err := json.Marshal(mount.join(readyPath))
	if err != nil {
		ready = []byte(`"/_ready"`)
	}
	page := strings.Replace(waitingPageHTML, "__WAIT_STATE__", string(raw), 1)
	return strings.Replace(page, "__READY_URL__", string(ready), 1)
}

// safeRefreshURI 校验「能不能把挂载内的请求 URI 作为跳转目标」。
//
// 为什么需要：r.URL.RequestURI() 直接来自请求行、未经任何校验，而 Refresh 头的
// url= 是浏览器会自己解析并跳转的地址。根挂载下 `GET //evil.com/` 会被 Go 原样
// 保留（实测 r.URL.RequestURI() 就是 "//evil.com/"），浏览器把它当协议相对地址
// 解析成 https://evil.com/ —— 已登录用户会在 10 秒后被送往外站（开放重定向）。
//
// 语义与 auth.go 的 safeNext 一致：必须以单个 "/" 开头，且第二个字符不能又是 "/"
// 或 "\"（浏览器把 "\" 也当路径分隔符，"/\evil.com" 同样会落到外站）。
// 传入的必须是**剥完挂载前缀**的请求 URI（刚补完前缀的地址恰好以 "//" 开头，
// 直接校验会把合法地址全判掉）。
func safeRefreshURI(uri string) bool {
	if !strings.HasPrefix(uri, "/") {
		return false
	}
	if len(uri) > 1 && (uri[1] == '/' || uri[1] == '\\') {
		return false
	}
	return true
}

// serveWaitingPage 在 opencode 尚未就绪（或正在重启）时输出等待页。页面脚本会轮询
// /_ready，并在就绪后立即跳转；Refresh 头是无 JS 客户端的兜底路径。
// 传入的 r 已经剥掉挂载前缀（见 stripMount），因此两处对外地址都要用 mount 补回。
// serveGatewayUnsupported 告诉用户：这个 opencode 版本装不进网关子路径。
func serveGatewayUnsupported(w http.ResponseWriter, version string, mount proxyMount) {
	page := strings.NewReplacer("__VERSION__", version, "__DIRECT__", fmt.Sprintf("%s/_open_unsupported", mount.prefix)).Replace(gatewayUnsupportedHTML)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, page)
}

// gatewayUnsupportedHTML 是「版本与入口不匹配」的说明页。
const gatewayUnsupportedHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>该 opencode 版本不支持网关入口</title>
<style>
 body{margin:0;padding:32px 20px;font:14px/1.7 -apple-system,system-ui,"PingFang SC",sans-serif;color:#111;background:#fafafa}
 .card{max-width:520px;margin:0 auto;background:#fff;border:1px solid #e8e8ec;border-radius:12px;padding:22px}
 h1{font-size:17px;margin:0 0 10px}
 p{margin:0 0 10px;color:#444}
 code{background:#f3f3f5;border-radius:4px;padding:1px 5px;font-family:ui-monospace,Menlo,Consolas,monospace}
 .v{color:#c02626;font-weight:600}
</style></head><body>
<div class="card">
  <h1>opencode <span class="v">__VERSION__</span> 无法在网关入口下运行</h1>
  <p>这个版本的客户端会用<strong>站点根绝对路径</strong>去加载自己的前端资源（<code>/_assets/...</code>），
     挂在 <code>/app/opencodeconsole/opencode/</code> 下必然 404。这不是配置问题，是客户端本身不支持子路径。</p>
  <p>两个解决办法：</p>
  <p>1. 在控制台「概览 → 服务版本」里切到 <strong>2.2.3 或更新</strong>的版本（推荐，切完会自动启动）；</p>
  <p>2. 暂时用端口直连访问：<code class="v">http://&lt;NAS地址&gt;:8099/</code>（根挂载，不经过网关）。</p>
</div>
</body></html>`

// serveDiagPage 输出「网关连通性自检」页：同源、同前缀、同鉴权，不缓存。
func serveDiagPage(w http.ResponseWriter, mount proxyMount) {
	page := strings.Replace(diagPageHTML, "__PREFIX__", mount.prefix, 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(page)))
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, page)
}

func serveWaitingPage(w http.ResponseWriter, r *http.Request, st proxyState, mount proxyMount) { // 兜底重载目标：合法就用当前请求地址（保留 query，刷新后回到同一页面），
	// 不合法（协议相对地址等，见 safeRefreshURI）则回落到挂载目录。
	target := mount.dir()
	if uri := r.URL.RequestURI(); safeRefreshURI(uri) {
		target = mount.joinURI(uri)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Refresh", "10; url="+target)
	w.WriteHeader(200)
	io.WriteString(w, waitingPageHTMLFor(st, mount))
}

// BackendChecker performs reachability checks on the upstream opencode port.
type BackendChecker struct {
	port int
}

func newBackendChecker(port int) *BackendChecker {
	return &BackendChecker{port: port}
}

func (b *BackendChecker) hostPort() string {
	return "127.0.0.1:" + strconv.Itoa(b.port)
}

func (b *BackendChecker) quick(timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(b.port), timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func (b *BackendChecker) wait(max time.Duration) bool {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		if b.quick(2 * time.Second) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return b.quick(1 * time.Second)
}

type reverseProxy struct {
	auth     *Auth
	opencode *OpencodeManager
	// boot 是控制台启动流水线的阶段（见 boot.go）。反代早于 opencode 启动即开始监听，
	// 就绪判定必须同时看它、opencode 端口与会话凭据，详见 state()。
	boot *bootState
	// runMu/runAt/runAlive 缓存“opencode 进程是否还在”（state() 里区分“启动中/已停止”
	// 用）。OpencodeManager.Running() 在 opencode 已不存在时会每次重扫 /proc，而等待页上的
	// 浏览器会持续轮询 /_ready —— 加一层 2 秒共享缓存，避免多个等待页把 /proc
	// 扫成热点（该值只影响等待页文案，滞后 2 秒无副作用）。
	runMu    sync.Mutex
	runAt    time.Time
	runAlive bool
	// mount 是这条监听对外占据的路径（见 proxyMount）：历史 TCP 端口是根挂载
	// （prefix 为空，路径原样转发）；控制台 admin socket 上的 opencode 挂载在
	// <AdminBaseURL>/opencode 子路径下，进站请求剥掉前缀、自留路径与跳转目标补回前缀。
	mount proxyMount
	// gatewayLine 标记这条监听是否为「平台网关那条线」（控制台 admin socket 上的
	// /opencode 挂载，见 AdminMux.opencodeUI）。只有它认网关注入的身份头（X-Trim-Username /
	// X-Trim-Isadmin / X-Trim-Userid）并据此跳过登录鉴权：该 socket 不在网络上
	// 暴露，只有本机网关进程能连；TCP 端口线在局域网内可达，认这三个头等于把
	// 端口鉴权交给客户端自己声明。
	gatewayLine bool
	// trusted 跳过 opencode 登录鉴权（仅用于挂在**控制台自己的 admin socket** 下的
	// 内部 opencode 挂载点：该 socket 不在网络上暴露，请求要么来自平台网关，要么来自本机
	// 受信进程；控制台本身也没有登录包装）。TCP 端口线与网关 socket 都不设它。
	trusted bool
	// account 是控制台的账号管理（见 account.go）：账号登录的回调路径是**反代自留路径**
	// （不转发给 opencode），由它与 admin 线共用同一个 handler —— 同一个登录尝试的进程内状态
	// 只此一份，两条线谁收到回调都能完成它。nil 表示该实例不支持（测试用小实例）。
	account *AdminMux
}

// proxyMount 描述反代对外的挂载点（baseurl）。
//
//   - prefix 为空：根挂载。反代直接占据站点根，请求路径原样转发给 opencode（历史行为，
//     TCP 端口监听即如此，端口见 AppConfig.ProxyPort）。
//   - prefix 非空（如 "/app/OpenCode/opencode"）：反代挂在子路径下。这类部署来自平台网关
//     ——它把 http://<fnip>:<port>/app/OpenCode/opencode 整段转发到控制台的 admin socket，
//     反代必须把前缀剥干净再转发给 opencode（opencode 只认 /、/api、/plugins 等根路径），
//     并把自留路径（/_login、/_logout、/_ready）与 302 目标重新加上前缀，使
//     浏览器始终留在子路径下。
//
// opencode 0.1.7-alpha.1 起其前端产物完全按文档相对路径生成（index 由
// opencode-host-frontend-static 注入 <base href="./">，插件 bundle / API / SSE / 流
// mux 都用去前导斜杠的相对形式），因此浏览器会自动把地址拼成
// "<prefix>/api/..."，opencode 侧不需要任何 baseurl 配置——配对成立的唯一条件就是
// 反代把前缀剥离干净（并保持 URL 以 "/" 结尾，相对路径的基准才是挂载目录）。
type proxyMount struct {
	prefix string // 形如 "/app/OpenCode/opencode"，无尾斜杠；空串表示根挂载
}

// newProxyMount 归一化挂载前缀：空串或 "/" 表示根挂载；其余去掉尾斜杠并补前导斜杠。
func newProxyMount(baseURL string) proxyMount {
	p := strings.TrimSpace(baseURL)
	if p == "" || p == "/" {
		return proxyMount{}
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return proxyMount{prefix: strings.TrimRight(p, "/")}
}

func (m proxyMount) root() bool { return m.prefix == "" }

// dir 返回浏览器可见的挂载目录（根挂载即 "/"）。
func (m proxyMount) dir() string { return m.prefix + "/" }

// join 把反代自留的绝对路径（/_login、/_logout、/_ready）拼成浏览器可见路径。
func (m proxyMount) join(path string) string { return m.prefix + path }

// joinURI 把挂载内的请求 URI（以 "/" 开头，可带 query）拼成浏览器可见地址。
func (m proxyMount) joinURI(uri string) string {
	if !strings.HasPrefix(uri, "/") {
		return m.dir()
	}
	return m.prefix + uri
}

// strip 把请求路径换算成挂载内路径。返回的 path 以 "/" 开头（挂载根为 "/"），
// 空串表示「挂载点本身但缺尾斜杠」；第二个返回值表示该路径是否属于本挂载。
func (m proxyMount) strip(path string) (string, bool) {
	if m.root() {
		return path, true
	}
	if path == m.prefix {
		return "", true
	}
	if strings.HasPrefix(path, m.prefix+"/") {
		return path[len(m.prefix):], true
	}
	return "", false
}

func newReverseProxy(a *Auth, opencode *OpencodeManager, boot *bootState) *reverseProxy {
	// TCP 端口监听（根挂载）：不认网关注入的身份头，见 gatewayLine。
	return newReverseProxyMount(a, opencode, boot, "", false)
}

// withAccount 挂上控制台的账号管理（只为它自留的登录回调路径，见 account.go）。
//
// 不放进构造器参数：绝大多数构造点（各测试）不需要它，多一个参数只是噪声。
func (p *reverseProxy) withAccount(account *AdminMux) *reverseProxy {
	p.account = account
	return p
}

func newReverseProxyMount(a *Auth, opencode *OpencodeManager, boot *bootState, baseURL string, gatewayLine bool) *reverseProxy {
	if boot == nil {
		boot = newBootState()
	}
	return &reverseProxy{auth: a, opencode: opencode, boot: boot, mount: newProxyMount(baseURL), gatewayLine: gatewayLine}
}

// stripMount 在进入任何业务分支之前把挂载前缀剥掉：
//   - 根挂载原样返回；
//   - 挂载点本身（"<prefix>" 无尾斜杠）重定向到目录 "<prefix>/"。opencode 前端的
//     <base href="./"> 以「目录」为基准，缺尾斜杠会让相对路径解析到站点根，
//     资源与 API 全部跑出子路径；
//   - "<prefix>/..." 返回剥掉前缀的请求副本（原始 r 保持不变，等待页的 Refresh
//     与登录跳转需要浏览器可见的带前缀地址）；
//   - 其余路径不属于本挂载（网关配置错误），直接 404 并说明本监听服务的挂载点。
func (p *reverseProxy) stripMount(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if p.mount.root() {
		return r, true
	}
	path, ok := p.mount.strip(r.URL.Path)
	if !ok {
		http.Error(w, "not found: this listener serves "+p.mount.dir(), http.StatusNotFound)
		return nil, false
	}
	if path == "" {
		target := p.mount.dir()
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		// 301 会把非 GET 请求降级成 GET；POST 等用 308 保持方法与请求体。
		code := http.StatusMovedPermanently
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			code = http.StatusPermanentRedirect
		}
		http.Redirect(w, r, target, code)
		return nil, false
	}
	stripped := r.Clone(r.Context())
	stripped.URL.Path = path
	if stripped.URL.RawPath != "" {
		// 保留转义形态（opencode 的插件 bundle 路径里带 ?? 与逗号，转义与否必须原样透传）。
		if raw, ok := p.mount.strip(stripped.URL.RawPath); ok && raw != "" {
			stripped.URL.RawPath = raw
		} else {
			stripped.URL.RawPath = ""
		}
	}
	return stripped, true
}

// getChecker returns a BackendChecker using the current OpencodePort from config.
// browserPrefix 返回浏览器可见的挂载前缀（如 /app/opencodeconsole/opencode）。
//
// 关键：飞牛网关把完整路径（含 /app/<appname>）**原样**转给 app.sock，控制台的挂载
// 前缀本身就是 AdminBaseURL + "/opencode"（见 admin.go 的 opencodeBase），也就是浏览器
// 看到的完整前缀。这里必须直接用它，不能再用「/app/<应用名> + 挂载路径」拼一次 ——
// 那会得到 /app/opencodeconsole/app/opencodeconsole/opencode，所有资源 404，页面白屏。
func (p *reverseProxy) browserPrefix() string {
	return strings.TrimRight(p.mount.dir(), "/")
}

func (p *reverseProxy) getChecker() *BackendChecker {
	cfg := GetConfig()
	return newBackendChecker(cfg.OpencodePort)
}

// opencodeAliveCached 是 OpencodeManager.Running() 的 2 秒共享缓存（见 reverseProxy 字段注释）。
func (p *reverseProxy) opencodeAliveCached() bool {
	p.runMu.Lock()
	defer p.runMu.Unlock()
	if time.Since(p.runAt) < 2*time.Second {
		return p.runAlive
	}
	p.runAlive = p.opencode.Running()
	p.runAt = time.Now()
	return p.runAlive
}

// state 汇总「现在能否把请求放行给 opencode」，同时给出等待页要显示的阶段。
//
// 放行需要同时满足三件事，缺一不可：
//  1. 启动流水线已收尾（boot 不再是 starting/auth/deps）——流水线收尾可能重启
//     opencode（例如 node-pty 的 pnpm install 之后），提前放行会让界面随即失效；
//  2. opencode 端口已监听；
//  3. 本代 opencode 的会话凭据已落定（SessionSettled）—— 否则带不出 opencode-auth-* cookie，
//     转发过去只会被 opencode 拒绝。
//
// 返回的 checker 复用本次端口探测的结果，避免热路径上重复拨号。
func (p *reverseProxy) state() (proxyState, *BackendChecker) {
	checker := p.getChecker()
	portUp := checker.quick(500 * time.Millisecond)
	settled := p.opencode.SessionSettled()
	phase, detail := p.boot.get()
	// 「未安装」阶段一旦过期就作废：启动阶段只有 main.go 能写，而控制台起来之后很可能
	// 是用户在概览页装好版本并点了「切换」——此后等待页再说「尚未安装 opencode 服务，请先下载
	// 一个版本」就是错的（切换后 opencode 启动失败时更糟：那句指引会一直挂着，真正的原因只在
	// 日志里）。已选中并装着版本时按常规阶段显示（启动中 / 已停止 / 换凭据）。
	// 只在 phase 恰好是 not-installed 时多读一次配置，反代热路径上就不必每次 stat 版本目录。
	if phase == phaseNotInstalled && p.opencode.selectedOpencodeVersion() != "" {
		phase, detail = phaseStarting, ""
	}

	// 端口已通但凭据还没落定：让后台探测一次上一次留下的 cookie 是否仍然有效
	// （带节流与去重，不阻塞这里）。opencode 的 opencode-auth-* 由持久签名密钥签发，跨重启
	// 有效：插件市场自重启、node-pty 重启这类场景通常根本不需要等新的 token。
	// 探测成功会自行落定，下一次轮询就放行。
	if portUp && !settled {
		p.opencode.EnsureAuthProbe()
	}

	booting := p.boot.booting()
	switch {
	case portUp && settled && !booting && !userActionPhase(phase):
		// 显式原因（启动失败 / 未自动启动 / 未安装）优先：控制台重启时 opencode 可能
		// 还在跑（Start 会以 "already running" 失败），此时端口与旧代号都“就绪”，
		// 但本进程手里没有会话 cookie —— 放行只会看到 401，不如把失败原因留在
		// 等待页上。
		return proxyState{Phase: phaseReady, Ready: true, Detail: detail}, checker
	case portUp && p.opencode.SessionAuthFailed():
		// 本代凭据确认拿不到：停在等待页并给出可操作提示（后台仍在补偿，见
		// StartAuthRepair）。放在 booting 之前：captureOpencodeSession 已经结束、流水线
		// 可能还在装 node-pty，用户应该立刻看到「拿不到凭据」而不是继续转圈。
		// 启动失败 / 未自动启动 / 未安装这些显式原因优先，不被这里改写。
		if !userActionPhase(phase) {
			phase = phaseAuthFailed
			detail = ""
		}
	case booting:
		// 启动流水线进行中：即使端口已通也不放行，按流水线的阶段显示等待页。
	case !portUp:
		// 端口未监听。流水线之外只有几种情况要区分：显式说明（启动失败 / 未自动
		// 启动）原样保留；进程还在（自重启、更新后拉起）显示“启动中”；进程不在
		// （用户手动停止）显示“已停止”。凭据失败在这里不单独呈现：端口都没通，
		// 该说的事实是“还没起来 / 已经停了”，而不是“拿不到凭据”。
		if !userActionPhase(phase) {
			if p.opencodeAliveCached() {
				phase = phaseStarting
			} else {
				phase = phaseStopped
			}
			detail = ""
		}
	default:
		// 端口通了但凭据还没换到：继续等凭据。只在不处于 failed/disabled 时改写
		// 阶段 —— opencode 启动失败（或未自动启动）而端口恰好被旧进程占着时，必须原样
		// 保留 phase 与 detail，否则等待页只剩转圈、看不到失败原因。
		if !userActionPhase(phase) {
			phase = phaseAuth
			detail = ""
		}
	}
	return proxyState{Phase: phase, Detail: detail}, checker
}

// serveReadyState 输出等待页轮询用的就绪状态（JSON）。不缓存：轮询必须拿到实时值。
func (p *reverseProxy) serveReadyState(w http.ResponseWriter, st proxyState) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, st)
}

func (p *reverseProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 平台健康探测端点（FPK checkport）：不做鉴权、不做挂载剥离，
	// 服务进程活着且监听可用即 200。放在所有业务分支之前。
	if r.URL.Path == "/health" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	// 子路径挂载：先剥离挂载前缀，后续所有分支（鉴权、握手、就绪门禁、等待页、
	// 转发）都工作在「挂载内路径」上——opencode 只认根路径，剥干净才能命中它的
	// /、/api、/plugins 路由。
	stripped, ok := p.stripMount(w, r)
	if !ok {
		return
	}
	r = stripped
	// 飞牛网关访问：网关那条线（gatewayLine）上的请求带网关注入的身份头，说明飞牛
	// OS 已完成登录认证，因此跳过 opencode 登录鉴权。端口线不认这些头。
	// 注意跳过鉴权不等于跳过就绪门禁：等待页、/_ready 轮询与 opencode 会话凭据判定都照旧。
	gw, viaGateway := gatewayVisitor{}, false
	if p.gatewayLine {
		gw, viaGateway = parseGatewayVisitor(r)
	}
	if p.auth.handleAuthRoutes(w, r, p.mount) {
		return
	}
	// WebSocket upgrade: forward the raw connection to opencode after the auth gate.
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		p.handleUpgrade(w, r, viaGateway)
		return
	}
	st, checker := p.state()
	// 鉴权先于就绪判断。反代从控制台启动的第一刻就在监听，此时 opencode 往往还没起来：
	// 若沿用旧的「先看 opencode 是否就绪、再鉴权」顺序，访客在控制台启动期间只能看到
	// 等待页而无法登录。现在未登录先给登录页，登录后再看等待页/放行。
	//
	// 控制台不再有插件市场，回环地址下免鉴权的旧特权分支也随之一并删除。
	if !p.trusted && !viaGateway && !p.auth.isAuthed(r) {
		// next 记的是挂载内路径（如 "/api/x"），登录成功后由 handleAuthRoutes
		// 用 mount.join 补回前缀，浏览器因此留在子路径下。
		next := safeNext(r.URL.Path + "?" + r.URL.RawQuery)
		http.Redirect(w, r, p.mount.join(authLogin)+"?next="+url.QueryEscape(next), http.StatusFound)
		return
	}
	// 账号登录回调是**反代自留路径**（不转发给 opencode）：放在就绪门禁之前 —— 回调本身只需要
	// 控制台处理（核验并写凭据），opencode 没起来也能先落地。根挂载线不会剥挂载前缀，所以带
	// 前缀的那条写法也要认（见 accountCallbackMountPaths）。
	if p.account != nil && r.Method == http.MethodGet {
		for _, cb := range accountCallbackMountPaths(mountRenv(p)) {
			if r.URL.Path == cb {
				p.account.handleAccountCallback(w, r)
				return
			}
		}
	}
	if r.URL.Path == readyPath {
		p.serveReadyState(w, st)
		return
	}
	// 自检页放在就绪门禁之前：opencode 没起来时也能打开，用来判断「是服务没起」
	// 还是「网关这条路不通」。
	if r.URL.Path == diagPath {
		serveDiagPage(w, p.mount)
		return
	}
	if !st.Ready {
		serveWaitingPage(w, r, st, p.mount)
		return
	}
	// 2.0.x / 2.2.x 在子路径下也能跑通（实测 2.0.0 完整加载项目与会话列表）：
	//   1. index 里的静态资源由 rewriteAbsPaths 补前缀；
	//   2. 服务基址（location.origin）与路由 pathname 在 bundle 里改写；
	//   3. 预加载助手写死的 "/" 与 SDK 的 new URL(path, baseUrl) 一并改写；
	//   4. 版本自带的严格 CSP 里补登记我们注入的内联脚本哈希（见 relaxCSPForInjectedScripts）；
	//   5. 根作用域的 Service Worker 直接 404 拦掉（见 forward 开头）。
	// 因此不再按版本拦截；只有拿不到版本号时才走兜底说明页（配置异常）。
	if p.mount.prefix != "" {
		if v := p.opencode.selectedOpencodeVersion(); v == "" {
			serveGatewayUnsupported(w, v, p.mount)
			return
		}
	}
	// 记录访问：端口访问按 opencode 会话令牌记（IP、最近访问时间、登录有效期），
	// 网关访问按飞牛用户记（网关不签会话 cookie，列表里只标记「网关访问」）。
	if viaGateway {
		p.auth.recordGatewayVisitor(gw)
	} else if !p.auth.recordVisitor(r) {
		// 端口线没有 opencode 会话（登录鉴权关闭或已由反代注入凭据）：按客户端 IP 记一条
		// 「端口直连」，否则登录列表在免登录模式下永远是空的。
		p.auth.recordDirectVisitor(realIP(r))
	}
	p.forward(w, r, checker)
}

// forwardingTraceHeaders 是「中间写代理」的痕迹头。外部代理（nginx / CF 等）会加上
// Forwarded / x-forwarded-for / x-real-ip 一类；把这类痕迹原样转给 opencode 会被当作
// isProxiedRequest 认 cf-connecting-ip / x-forwarded-for。反代转发给 opencode 前整份删掉。
var forwardingTraceHeaders = []string{
	"Forwarded",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Real-Ip",
	"Cf-Connecting-Ip",
}

// handleUpgrade proxies a WebSocket upgrade by hijacking the client connection
// and piping raw bytes to the opencode upstream, mirroring proxy.js upgradeHandler.
// viaGateway 表示该请求来自飞牛网关那条线且带网关身份头：飞牛 OS 已认证，跳过
// 面板登录鉴权（与 HTTP 分支同一份判定）。
func (p *reverseProxy) handleUpgrade(w http.ResponseWriter, r *http.Request, viaGateway bool) {
	// Auth guard: browsers can't follow a 302 on an upgrade, so reject with 401.
	// 与 HTTP 请求一致，WebSocket 连接也必须通过面板登录鉴权（opencode_session），
	// 不得仅凭 opencode 的会话 cookie 放行，以免绕过控制台登录鉴权。
	if !p.trusted && !viaGateway && !p.auth.isAuthed(r) {
		hj, ok := w.(http.Hijacker)
		if ok {
			conn, _, _ := hj.Hijack()
			conn.Write([]byte("HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n"))
			conn.Close()
		} else {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}
		return
	}
	// 放行门禁与 HTTP 分支共用同一份判定（reverseProxy.state）——AGENTS 明确要求
	// 放行只有一个入口。旧实现在这里单独查 SessionSettled + 端口，漏掉了 boot
	// 阶段：opencode 端口恰好被上一代进程占着时，启动流水线（starting/auth/deps）尚未
	// 收尾也能升级成功，随后流水线收尾重启 opencode，刚建立的连接立刻失效。
	st, checker := p.state()
	if !st.Ready && (st.Phase == phaseStarting || st.Phase == phaseStopped) {
		// 保留原有的 10 秒容忍窗口：opencode 自重启（市场一键重启）期间端口会短暂消失，
		// 此时客户端已在界面上，等它回来比立刻 503 更友好。
		// 容忍范围刻意限定在「流水线已收尾的启动中/已停止」两种阶段：boot 处于
		// starting/auth/deps 时 state() 给的是流水线阶段，必须立刻 503（等也没用，
		// 流水线收尾还会再重启一次 opencode）；凭据未落定（auth）同理，等的是另一件事。
		if checker.wait(10 * time.Second) {
			st, checker = p.state()
		}
	}
	if !st.Ready {
		// 凭据未落定时上游会因缺少 opencode-auth-* cookie 拒绝升级，直接 503 让客户端稍后重试。
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return
	}
	client, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	_ = brw.Flush()

	upstream := checker.hostPort()
	proxy, err := net.Dial("tcp", upstream)
	if err != nil {
		client.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		client.Close()
		return
	}
	// Rebuild the request line and headers, dropping browser-only hop headers.
	var b strings.Builder
	target := "ws://" + upstream + r.URL.RequestURI()
	u, _ := url.Parse(target)
	b.WriteString("GET " + u.RequestURI() + " HTTP/1.1\r\n")
	headers := r.Header.Clone()
	// 只转发 opencode 自己的会话 cookie（与 HTTP 分支同一处理）：先无条件清掉控制台的
	// opencode_session，再按需写入 opencode 的 cookie —— opencode 凭据为空是可达状态，此时
	// 不能让控制台登录 cookie 跟着升级请求一起送到 opencode 及其插件那里。
	headers.Del("Cookie")
	// opencode 启动时一次性 token 已用于换取会话 cookie；WebSocket 升级请求
	// 同样携带该 cookie、访问不带 token 的地址以通过 opencode 验证。
	if ck := p.opencode.AuthCookie(); ck != "" {
		headers.Set("Cookie", ck)
	}
	// WebSocket 升级同样带上 Basic（见 forward 的说明）。
	if pw := p.opencode.Token(); pw != "" {
		headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("opencode:"+pw)))
	}
	for _, h := range []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Connection", "Upgrade"} {
		headers.Del(h)
	}
	// 与 HTTP 分支同一策略：不向 opencode 暴露「中间有代理」的痕迹（见 forward），
	// 否则带回环栅栏的插件会拒掉经网关/端口来的 WebSocket 升级。
	for _, name := range forwardingTraceHeaders {
		headers.Del(name)
	}
	headers.Set("Host", upstream)
	headers.Set("Connection", "Upgrade")
	headers.Set("Upgrade", "websocket")
	//headers.Del("Sec-WebSocket-Key") // keep the client's original key
	for k, vv := range headers {
		for _, v := range vv {
			b.WriteString(k + ": " + v + "\r\n")
		}
	}
	b.WriteString("\r\n")
	proxy.Write([]byte(b.String()))

	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := client.Read(buf)
			if n > 0 {
				if _, werr := proxy.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		proxy.Close()
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := proxy.Read(buf)
			if n > 0 {
				if _, werr := client.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		client.Close()
	}()
}

// proxyTransport 是所有转发请求共用的 HTTP transport（见 forward）。
//
// 为什么可以共享：转发目标只有本机 opencode 一个地址（127.0.0.1:<当前 OpencodePort>），
// 鉴权（Cookie 改写）与挂载换算都在 header / URL 层面完成，transport 自身不携带
// 任何请求状态，复用它不会串味；连接池也只按 hostPort 分桶。
// 为什么必须共享：原实现每个请求新建 &http.Transport{}，连接永不复用 —— 每个请求
// 一次新 TCP 握手并留下一批 TIME_WAIT，控制台轮询 / opencode 前端轮询时尤其明显。
// opencode 端口切换（设置页改 opencodePort）不需要重建 transport：连接按 hostPort 复用，
// 旧 hostPort 上的空闲连接在 IdleConnTimeout 后自然过期，新端口的连接按需新建。
//
// DisableCompression 必须保持 true：反代要自行改写 HTML（见 forward 里的 encoded
// 判断与 injectIntoHTML），若让 Go 自动补 Accept-Encoding: gzip 并透明解压，改写面对
// 的就是解压后的字节、还会与 opencode 原本的 Content-Encoding 语义打架；反代已显式发
// accept-encoding: identity。
var proxyTransport = &http.Transport{
	DisableCompression: true,
	// opencode 前端会并发拉取多个插件 bundle、SSE 与轮询请求，单 host 的空闲连接给足，
	// 避免每次突发都要重新握手；IdleConnTimeout 让空闲连接自然回收，不留长尾。
	MaxIdleConns:        64,
	MaxIdleConnsPerHost: 32,
	IdleConnTimeout:     30 * time.Second,
}

// sensitiveQueryKeys 是日志里必须脱敏的查询参数名。opencode 的 API 把目录、会话等
// 信息都放在 query 里，整条 URI 记下来排障最有用；但 token / 密码也可能被插件或
// 网关顺手带在 query 上，这些值不能写进日志文件（日志页对已登录用户可见，归档还会
// 被下载走）。只替换值，保留参数名，便于确认「确实带了凭据」。
var sensitiveQueryKeys = map[string]bool{
	"auth_token": true, "token": true, "access_token": true, "refresh_token": true,
	"password": true, "passwd": true, "secret": true, "api_key": true,
	"apikey": true, "key": true,
}

// proxyURIForLog 返回 path?query 形式的完整 URI，并对敏感参数的值做脱敏。
// 用 EscapedPath 而不是 Path：日志里保留 %2F 之类的编码，复制出来就能直接 curl。
func proxyURIForLog(u *url.URL) string {
	if u == nil {
		return ""
	}
	s := u.EscapedPath()
	if s == "" {
		s = "/"
	}
	if u.RawQuery != "" {
		if vals, err := url.ParseQuery(u.RawQuery); err == nil {
			redacted := false
			for k := range vals {
				if sensitiveQueryKeys[strings.ToLower(k)] {
					vals[k] = []string{"REDACTED"}
					redacted = true
				}
			}
			if redacted {
				s += "?" + vals.Encode()
			} else {
				s += "?" + u.RawQuery
			}
		} else {
			// query 本身不合法时仍按原文记录，但把明显的敏感赋值替换掉。
			s += "?" + redactQueryText(u.RawQuery)
		}
	}
	// 文件树请求的 path 是 URL 编码后的长路径，截断防止单行日志过长。
	const maxURI = 700
	if len(s) > maxURI {
		s = s[:maxURI] + "…"
	}
	return s
}

// redactQueryText 处理 url.ParseQuery 失败的 query（典型是含 ; 的旧式写法）：
// 按 & 与 ; 逐项切开，只替换敏感参数的值，其它字符原样保留。
func redactQueryText(q string) string {
	var b strings.Builder
	for len(q) > 0 {
		i := strings.IndexAny(q, "&;")
		var part, sep string
		if i < 0 {
			part, q = q, ""
		} else {
			part, sep, q = q[:i], q[i:i+1], q[i+1:]
		}
		k := part
		if j := strings.IndexByte(part, '='); j >= 0 {
			k = part[:j]
		}
		if sensitiveQueryKeys[strings.ToLower(k)] {
			b.WriteString(k)
			b.WriteString("=REDACTED")
		} else {
			b.WriteString(part)
		}
		b.WriteString(sep)
	}
	return b.String()
}

// clipLogText 把日志字段截到 max 字节，避免超长 Referer / UA 把一行撑爆。
func clipLogText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// errorBodySnippet 在 4xx/5xx 且响应体很小、是 JSON/纯文本时读出内容，读完再塞回
// resp.Body，调用方照常转发。opencode 的失败响应通常是
// {"name":"NotFoundError","data":{"message":"..."}}，把 message 记下来才能一眼分清
// 是「会话已删除」还是「目录不存在」；流式响应和大响应一律不碰，避免影响 SSE。
func errorBodySnippet(resp *http.Response, limit int64) string {
	if resp == nil || resp.Body == nil || resp.StatusCode < 400 {
		return ""
	}
	// HEAD 没有响应体，但 Content-Length 可能报的是 GET 的长度；读会把连接读空。
	if resp.Request != nil && resp.Request.Method == http.MethodHead {
		return ""
	}
	// Content-Length 未知时可能是流式响应（SSE / 下载），直接跳过。
	if resp.ContentLength < 0 || resp.ContentLength > limit {
		return ""
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "json") && !strings.Contains(ct, "text/plain") {
		return ""
	}
	// 最多读到声明的长度 +1：既不会在「声明偏小」时截断响应，也不会被无限流卡住。
	buf, err := io.ReadAll(io.LimitReader(resp.Body, resp.ContentLength+1))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(buf))
	if err != nil || int64(len(buf)) != resp.ContentLength {
		return ""
	}
	return clipLogText(strings.Join(strings.Fields(string(buf)), " "), 300)
}

func (p *reverseProxy) forward(w http.ResponseWriter, r *http.Request, checker *BackendChecker) {
	prefix := p.browserPrefix()
	// 子路径部署时屏蔽 opencode 的 Service Worker：它的作用域是站点根，会把整个
	// 飞牛域名接管走，且预缓存清单全是 /_assets 绝对路径（实测会刷出几百个 404）。
	if prefix != "" && r.URL.Path == "/sw.js" {
		http.NotFound(w, r)
		return
	}
	upstream := "http://" + checker.hostPort()
	// 诊断：写请求（非 GET/HEAD 的 /api/*）进站、出站各记一条，用来区分三种情况：
	// 请求根本没到控制台（日志里没有 >>）、到了但上游失败（<< upstream error）、
	// 到了并拿到状态码（<< -> N）。只记方法与路径，不记 body（可能含提示词）。
	// host / origin / ip 必须记：经飞牛网关与 FN Connect 转发时，同一份日志里既有局域网
	// 也有公网域名，不记 host 就分不清是哪条链路、哪个地址出的问题。
	traceStart := time.Now()
	traceWrite := r.Method != http.MethodGet && r.Method != http.MethodHead &&
		strings.Contains(r.URL.Path, "/api/")
	if traceWrite {
		// in=-1 表示浏览器发来的是 chunked（没有 Content-Length）—— 手机 WebView 把
		// Request 的流式 body 发出来时就是这个形态，是「body 空 / 连接被掐断」的关键证据。
		logInfo("[proxy] >> %s %s in=%d te=%v ct=%q host=%s origin=%q ip=%s ua=%q",
			r.Method, r.URL.Path, r.ContentLength, r.TransferEncoding, r.Header.Get("Content-Type"),
			r.Host, r.Header.Get("Origin"), realIP(r), clipUA(r.UserAgent()))
	}
	// 请求体必须带着明确的 Content-Length 交给 opencode：
	//   - http.NewRequest 对 io.ReadCloser 不推断长度，默认走 chunked；
	//   - opencode（Node/Bun）在「chunked 且没有 content-length」时会把 POST body 读成空，
	//     所有写接口报 400 `Expected object`（新建会话、refresh 等）。
	// 长度未知（上游用 chunked 转发）时先把 body 读出来再重建，拿到确定长度。
	var reqBody io.Reader = r.Body
	contentLength := r.ContentLength
	if r.Body != nil && r.ContentLength < 0 {
		buf, rerr := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if rerr != nil {
			http.Error(w, "Bad request body", http.StatusBadRequest)
			return
		}
		reqBody = bytes.NewReader(buf)
		contentLength = int64(len(buf))
	}
	// opencode 2.4.x 的 POST /api/session 要求 body 是 JSON object（空对象即可，
	// 后端会用 cwd 建会话）；但前端在没有当前项目时会调 session.create()，
	// SDK 把 undefined 当 body，发出零长度请求 → 400 Expected object。
	// 本地实测：无 body = 400；body={} = 200（返回 projectID/location）。
	// 只对「创建会话且确实没有 body」补一个空对象，其它请求原样转发。
	if r.Method == http.MethodPost && contentLength == 0 && strings.HasSuffix(r.URL.Path, "/api/session") {
		reqBody = strings.NewReader("{}")
		contentLength = 2
	}
	outReq, err := http.NewRequest(r.Method, upstream+r.URL.RequestURI(), reqBody)
	if err != nil {
		http.Error(w, "Bad upstream request", http.StatusBadRequest)
		return
	}
	if contentLength >= 0 {
		outReq.ContentLength = contentLength
		outReq.TransferEncoding = nil
	}
	outReq.Header = r.Header.Clone()
	// 只转发 opencode 自己的会话 cookie（见 OpencodeManager.ExchangeToken）：先无条件清掉
	// 控制台的 opencode_session —— 它不是给 opencode 的，而在 opencode 凭据为空时（从未换取到
	// 或旧 cookie 探测未通过，见 captureOpencodeSession）原样转发等于把控制台登录凭据交给
	// opencode 及其插件。随后再按需设置 opencode 的 cookie。
	outReq.Header.Del("Cookie")
	if ck := p.opencode.AuthCookie(); ck != "" {
		outReq.Header.Set("Cookie", ck)
	}
	// opencode 只认 Basic（用户名固定 opencode）/ auth_token / 会话 cookie，不认 Bearer。
	// 控制台启动时从 `server password <pw>` 捕获了密码，这里统一注入 Basic：
	// 局域网端口直连与飞牛网关访问都不再弹登录框。
	if pw := p.opencode.Token(); pw != "" {
		outReq.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("opencode:"+pw)))
	}
	if outReq.Header.Get("sec-fetch-site") != "" {
		outReq.Header.Set("sec-fetch-site", "same-origin")
	}
	outReq.Host = checker.hostPort()
	// 反代是 opencode 的唯一入口（opencode 只监听 127.0.0.1），且请求到这里之前已经过控制台
	// 登录鉴权或飞牛网关身份；因此不向 opencode 及其插件暴露「中间有代理」的痕迹。
	// 这里的回环闸门（restart/status 一类接口、/api/opencode-skill-explorer/* 等）必须保留：
	// /api/opencode-skill-explorer/*）都靠「回环对端 + 无转发标记头 + Host 是回环
	// authority」判断是不是本机直连 —— 只要反代追加 x-forwarded-*，就会得到
	// 403 `forbidden: loopback-only`，而逐个插件补路径白名单只会持续欠账
	// （技能中心就是漏网的那一次）。控制台自己的访客 IP 记录读的是**进站**请求头
	// （auth.go 的 realIP），不依赖这里发出去的那份。
	for _, name := range forwardingTraceHeaders {
		outReq.Header.Del(name)
	}
	if outReq.Header.Get("origin") != "" {
		outReq.Header.Set("origin", "http://"+checker.hostPort())
	}
	outReq.Header.Set("accept-encoding", "identity")

	resp, err := proxyTransport.RoundTrip(outReq)
	if err != nil {
		if traceWrite {
			logWarn("[proxy] << %s %s upstream error after %s: %v",
				r.Method, r.URL.Path, time.Since(traceStart).Round(time.Millisecond), err)
		}
		http.Error(w, "Proxy error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if traceWrite {
		// 出站记录按状态码定级：≥500 记 ERROR、4xx 记 WARN、其余 INFO —— 日志页里
		// 一眼就能看出「这条写请求被上游拒了」，不用再逐行比对状态码。
		lv := levelInfo
		switch {
		case resp.StatusCode >= 500:
			lv = levelError
		case resp.StatusCode >= 400:
			lv = levelWarn
		}
		// in   = 浏览器发来的 Content-Length（-1 即 chunked）
		// sent = 转发给 opencode 的 Content-Length（控制台会把 chunked 先读成定长）
		logAt(lv, "[proxy] << %s %s -> %d in=%d sent=%d out=%d %s",
			r.Method, r.URL.Path, resp.StatusCode, r.ContentLength, outReq.ContentLength,
			resp.ContentLength, time.Since(traceStart).Round(time.Millisecond))
	}
	// 失败日志：所有 /api/* 的 4xx/5xx 都落盘，GET/HEAD 也不例外。
	// 之前只记写请求，浏览器恢复已删除的会话（GET /api/session/ses_... → 404）、
	// 文件树请求 NAS 上不存在的目录（GET /api/fs/list → 404）这类问题在日志里
	// 完全看不到。带完整 URI（query 里有目录/会话，敏感值脱敏）、耗时、来源页与 UA，
	// 下次再出现就能直接定位是哪个页面、哪个路径触发的。
	// 非 /api/ 的 GET（/_assets、*.js.map 等）不记：正常浏览和 DevTools 都会产生
	// 大量此类 404，记进来只会淹没真正的故障。
	if !traceWrite && strings.HasPrefix(r.URL.Path, "/api/") && resp.StatusCode >= 400 {
		lv := levelWarn
		if resp.StatusCode >= 500 {
			lv = levelError
		}
		body := errorBodySnippet(resp, 4096)
		logAt(lv, "[proxy] %s %s -> %d %s ref=%q ip=%s ua=%q body=%q",
			r.Method, proxyURIForLog(r.URL), resp.StatusCode,
			time.Since(traceStart).Round(time.Millisecond),
			clipLogText(r.Header.Get("Referer"), 200), realIP(r), clipUA(r.UserAgent()), body)
	}
	// 非 /api/ 的写请求（插件回环接口等）不走上面的成对记录，单独记一条 4xx/5xx。
	// 只记方法、路径、状态和实际发出的 content-length，不记 body —— 可能含用户提示词。
	if !traceWrite && resp.StatusCode >= 400 && r.Method != http.MethodGet && r.Method != http.MethodHead {
		logWarn("[proxy] %s %s -> %d (content-length=%d, sent-length=%d, transfer-encoding=%v)",
			r.Method, r.URL.Path, resp.StatusCode, r.ContentLength, outReq.ContentLength, r.TransferEncoding)
	}

	// 注意：这里刻意不追加 access-control-allow-origin。全仓没有跨源调用方
	// （后端只有这一处 CORS 代码、前端也没有跨源请求），无条件放开 CORS 只会让
	// 任意站点都能读取已登录用户的转发响应。
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	// opencode 2.0.x / 2.2.x 的 index 响应带 Content-Security-Policy，script-src 只
	// 放行它自己那段内联脚本的哈希。不把我们注入的两段内联脚本登记进去，浏览器会
	// 直接拒绝执行它们 —— 前缀兜底（fetch/EventSource 改写、SW 屏蔽）全部失效，
	// 表面上像是「网关改写没生效」，实际是 CSP 拦的。
	if prefix != "" {
		if csp := w.Header().Get("Content-Security-Policy"); csp != "" {
			if relaxed := relaxCSPForInjectedScripts(csp, prefix); relaxed != csp {
				w.Header().Set("Content-Security-Policy", relaxed)
			}
		}
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	enc := strings.ToLower(resp.Header.Get("Content-Encoding"))
	encoded := enc == "gzip" || enc == "br" || enc == "deflate" || enc == "zstd"

	if strings.HasPrefix(ct, "text/event-stream") {
		w.Header().Set("cache-control", "no-cache, no-transform")
		w.Header().Set("x-accel-buffering", "no")
		w.Header().Del("Content-Length")
		// 诊断（2.3.23）：远程 / 中继访问时数据会晚 20~30 秒，先分清责任在哪一段。
		// 这组日志只记连接级统计，不含事件内容：
		//   start/end 成对出现 → 连接活了多久；
		//   real= 是上游事件字节、pad= 是我们自己顶缓冲的注释字节；
		//   gapMax = 相邻两次写出之间的最大间隔（gapMax 大 = 我们这边长时间没写出）；
		//   viaGw/gwUser 标明是否经飞牛网关、是哪个账号；
		// 同一路径短时间内出现多条 end（dur 很短）则是客户端在反复重连。
		sseStart := time.Now()
		// 这里在 forward 里，ServeHTTP 解析过的网关访客信息不在作用域内；重新解析一次
		// （只读几个请求头，开销可以忽略），用于日志标注这条流是否经飞牛网关。
		sseGw, sseViaGw := gatewayVisitor{}, false
		if p.gatewayLine {
			sseGw, sseViaGw = parseGatewayVisitor(r)
		}
		sseUA := r.UserAgent()
		if len(sseUA) > 72 {
			sseUA = sseUA[:72] + "…"
		}
		var sseMu sync.Mutex
		var sseReal, ssePad, sseWrites int64
		var sseGapMax time.Duration
		sseLast := sseStart
		sseStat := func(n int, real bool) {
			if n <= 0 {
				return
			}
			sseMu.Lock()
			now := time.Now()
			if gap := now.Sub(sseLast); gap > sseGapMax {
				sseGapMax = gap
			}
			sseLast = now
			sseWrites++
			if real {
				sseReal += int64(n)
			} else {
				ssePad += int64(n)
			}
			sseMu.Unlock()
		}
		logInfo("[sse] start %s %s viaGw=%v gwUser=%d ua=%q ct=%q enc=%q",
			r.Method, r.URL.Path, sseViaGw, sseGw.UserID, sseUA, ct, enc)
		defer func() {
			sseMu.Lock()
			real, pad, writes, gap := sseReal, ssePad, sseWrites, sseGapMax
			sseMu.Unlock()
			logInfo("[sse] end %s %s viaGw=%v dur=%s real=%dB pad=%dB writes=%d gapMax=%s",
				r.Method, r.URL.Path, sseViaGw,
				time.Since(sseStart).Round(time.Millisecond), real, pad, writes,
				gap.Round(time.Millisecond))
		}()
		w.WriteHeader(resp.StatusCode)
		// 必须显式 Flush：Go 的 ResponseWriter 带 4KB 的 bufio，WriteHeader 只是把状态
		// 记下来，真正发到 socket 要等缓冲区填满或 handler 返回。opencode 的 SSE 事件
		// （server.connected、心跳、增量）每条只有几十字节，用 io.Copy 透传时会被一直
		// 攒在缓冲区里 —— 浏览器端 EventSource 迟迟收不到响应头，判定连接失败并反复
		// 重连，界面上就是「无法访问此服务器」+ 一串失败的 /api/event。控制台自己的
		// SSE 没这个问题，因为 sseSend 每次都 Flush（见 sse.go）。
		flush, _ := w.(http.Flusher)
		doFlush := func() {
			if flush != nil {
				flush.Flush()
			}
		}
		doFlush()

		// 中间层缓冲：不少隧道 / 端口映射会把响应头立刻放行、却把响应体攒在几 KB 的
		// 缓冲里，等攒够才往下发。opencode 的 server.connected 与心跳只有几十字节，
		// 于是浏览器「连接建立了、8 秒一个事件都没有」，界面报「无法访问此服务器」。
		// SSE 的注释行（以 ":" 开头）客户端一律忽略，用它把缓冲顶开没有任何副作用：
		// 连接建立时先灌 8KB，之后空转时定期补 1KB，真实事件就不会长期卡在缓冲里。
		var wmu sync.Mutex
		atLineStart := true
		lastWrite := time.Now()

		// 中继按字节攒够一批才向下转发：opencode 的 server.connected 只有几十字节，
		// 不补足就会整段卡在中间层 20–30 秒，浏览器等不到首帧便反复重连（日志里
		// 同一路径每 3 秒一条 start、旧连接还能挂 2 分钟就是这么来的）。SSE 注释行
		// 客户端一律忽略，补字节没有语义副作用。
		//
		// 只补首帧还不够，补的时机有两种：
		//   - 连续输出时，每 ssePadEvery 把「自上次补齐以来写出的字节」补到 64KB；
		//   - 输出停下时（ssePadQuiet），把最后剩下的一点也补满一批 —— 否则最后一条
		//     事件会一直躺在中继缓冲里，界面看起来像卡死（2.3.29 的日志里
		//     real=109B、之后 30 秒没有任何转发，正是这个原因）。
		// 两条都只在有真实字节待发时生效；连接空转只剩 1KB/8s 保活，不会长期按
		// 21KB/s 烧手机流量。局域网与端口直连完全不受影响。
		const ssePrimeTarget = int64(ssePrimeBytes)
		// 真实数据停下多久后把残余字节补满一批推出去。中继只在「攒够一批」时转发，
		// 而最后一条事件往往只有几十字节，不补就会一直躺在缓冲里。
		const ssePadQuiet = 1200 * time.Millisecond
		var sincePad int64
		var sseWritten int64
		lastPad := time.Now()
		lastReal := time.Now()
		// 首条真实事件要立刻补满一批并和它一起发出去（2.3.24 的做法）：客户端在
		// 连接建立后的头 1 秒内拿不到 server.connected 就会报「无法访问此服务器」，
		// 等 quiet 补齐（1.2 秒）已经太晚。
		firstReal := true
		padNow := func() {
			// 调用方必须已持有 wmu。
			if !sseViaGw || sincePad >= ssePrimeTarget {
				return
			}
			fill := ssePrimeTarget - sincePad
			if fill <= 4 {
				return
			}
			pad := ":" + strings.Repeat(" ", int(fill)-3) + "\n\n"
			if !atLineStart {
				pad = "\n" + pad
			}
			if pn, perr := w.Write([]byte(pad)); perr == nil {
				sseStat(pn, false)
				sseWritten += int64(pn)
				atLineStart = true
				lastWrite = time.Now()
				sincePad = 0
				lastPad = time.Now()
			}
		}

		wmu.Lock()
		if n, err := w.Write([]byte(":" + strings.Repeat(" ", 8192) + "\n\n")); err == nil {
			sseStat(n, false)
			sseWritten += int64(n)
			sincePad += int64(n)
		}
		doFlush()
		lastWrite = time.Now()
		wmu.Unlock()

		padDone := make(chan struct{})
		go func() {
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-padDone:
					return
				case <-t.C:
					wmu.Lock()
					// 空闲补齐：真实数据停下 ssePadQuiet 后，把还没凑够一批的字节补到 64KB
					// 推出去。没有这一步，最后一条事件（常常只有几十字节）会卡在中继
					// 的缓冲里，界面表现为「一直在等」。
					if sseViaGw && sincePad >= 256 && sincePad < ssePrimeTarget &&
						time.Since(lastReal) >= ssePadQuiet && time.Since(lastPad) >= time.Second {
						padNow()
						firstReal = false
						doFlush()
					} else if atLineStart && time.Since(lastWrite) > 6*time.Second {
						// 长时间没有任何数据（opencode 空闲）：只补 1KB 保活，避免
						// 连接被中间层按空闲超时切断。
						// 只在行首补：上游可能正好把一行写到一半，插进去会把那一行拼坏。
						// 事件块内部的注释行是合法的（解析时忽略），所以行首即可安全插入。
						if n, err := w.Write([]byte(":" + strings.Repeat(" ", 1024) + "\n\n")); err == nil {
							sseStat(n, false)
							doFlush()
							lastWrite = time.Now()
						}
					}
					wmu.Unlock()
				}
			}
		}()
		defer close(padDone)

		buf := make([]byte, 32*1024)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				wmu.Lock()
				_, werr := w.Write(buf[:n])
				if werr == nil {
					sseStat(n, true)
					sseWritten += int64(n)
					sincePad += int64(n)
					atLineStart = buf[n-1] == '\n'
					lastWrite = time.Now()
					lastReal = time.Now()
					// 经网关的流：距上次补齐已满 ssePadEvery 就再补一批（见 padNow 注释）。
					// 补字节只发生在有真实事件写出的时刻，所以回复结束、连接空转时不会
					// 继续烧流量，只剩下面的 1KB/8s 保活。
					if sseViaGw && (firstReal || time.Since(lastPad) >= ssePadEvery) {
						padNow()
						firstReal = false
					}
					doFlush()
				}
				wmu.Unlock()
				if werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}

	// 只有 HTML 需要改写（注入 bootstrapScript），JS 产物一律
	// 原样透传：反代已不再改写 bundle 字节（原因见上面那段说明），为原样写回而把一份
	// 几百 KB 的 bundle 读进内存只是白付一次拷贝。
	isHTML := strings.Contains(ct, "text/html")
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300

	// 子路径部署（飞牛网关）才需要改写静态产物：根挂载下 prefix 为空，一律原样透传。
	//   - HTML：补前缀 + 注入引导/兜底脚本（见 injectIntoHTML）；
	//   - CSS：url(/xxx) 是相对站点根写的，补前缀；
	//   - JS：只改「服务基址」那一个锚点（见 patchJSBase），其余字节不动。
	if prefix != "" && ok && !encoded {
		isCSS := strings.Contains(ct, "text/css")
		isJS := strings.Contains(ct, "javascript")
		if isCSS || isJS {
			body, rerr := io.ReadAll(resp.Body)
			if rerr != nil {
				logWarn("[proxy] failed to read upstream body for %s: %v", r.URL.Path, rerr)
				http.Error(w, "Bad upstream body", http.StatusBadGateway)
				return
			}
			if isCSS {
				body = bytes.ReplaceAll(body, []byte("url(/"), []byte("url("+prefix+"/"))
			} else {
				body = patchJSBase(body, prefix)
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(resp.StatusCode)
			w.Write(body)
			return
		}
	}

	if isHTML && ok && !encoded {
		body, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			// 上游中途断开（chunked 编码出错、opencode 被杀）时绝不能把已读到的截断字节当成
			// 「完整响应」返回：下面会把 Content-Length 重设为读到的长度，客户端因此
			// 拿到一份看起来完整、实际被截断的页面 —— 注入脚本被截掉半截、界面白屏，
			// 而控制台毫无线索。这里宁可 502。
			logWarn("[proxy] failed to read upstream body for %s: %v", r.URL.Path, rerr)
			http.Error(w, "Bad upstream body", http.StatusBadGateway)
			return
		}
		body = injectIntoHTML(body, prefix)
		// HTML 一律不缓存：这份文档被我们改写过（前缀、注入脚本），缓存住会出两种事故——
		// 换成新版本后浏览器仍用旧的改写结果（资源地址错/白屏），以及域名 + 局域网两个
		// 入口混用同一份缓存。opencode 的 assets 带内容 hash，缓存它们没问题。
		w.Header().Set("Cache-Control", "no-store, must-revalidate")
		w.Header().Del("ETag")
		w.Header().Del("Last-Modified")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(resp.StatusCode)
		w.Write(body)
		return
	}

	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func ip(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return strings.TrimPrefix(host, "::ffff:")
}

// mountRenv 取反代所在进程的运行时环境（账号回调的挂载换算要用；测试实例可能没有）。
func mountRenv(p *reverseProxy) *RuntimeEnv {
	if p.opencode == nil {
		return nil
	}
	return p.opencode.renv
}
