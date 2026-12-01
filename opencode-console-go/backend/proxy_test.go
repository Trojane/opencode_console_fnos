package main

import (
	"bytes"
	"strings"
	"testing"
)

// 2.0.0 的 index bundle 关键片段（取自实测产物，变量名与压缩后的写法保持一致）。
const oc200IndexSample = "var XP=`opencode.settings.dat:defaultServerUrl`;function ZP(e){let t=QP(),n=$P();return{setDefaultServer:eF},currentServerUrl:t,defaultServerUrl:n??t}}function QP(){return location.origin}function $P(){return null}"

// 2.0.0 的 preload helper 片段：把相对分包拼成站点根。
const oc200PreloadSample = "var e=function(e){return`/`+e},t={};"

// 2.0.0 的 API 客户端片段：new URL(path, baseUrl)，绝对 path 会丢掉 base 的路径。
const oc200SDKSample = "let r=new URL(t.path,e.baseUrl);for(let[e,n]of Object.entries(t.query??{}))"

// 2.0.0 的路由读取片段。
const oc200PathSample = "let e=window.location.pathname+window.location.search,t=window.history.state"

func TestPatchJSBase20IndexOrigin(t *testing.T) {
	prefix := "/app/opencodeconsole/opencode"
	out := string(patchJSBase([]byte(oc200IndexSample), prefix))

	if !strings.Contains(out, `function QP(){return location.origin+"/app/opencodeconsole/opencode"}`) {
		t.Fatalf("服务基址未补前缀：%s", out)
	}
}

func TestPatchJSBase20Preload(t *testing.T) {
	prefix := "/app/opencodeconsole/opencode"
	out := string(patchJSBase([]byte(oc200PreloadSample), prefix))

	if !strings.Contains(out, "return`"+prefix+"/`+e") {
		t.Fatalf("预加载助手未补前缀：%s", out)
	}
}

func TestPatchJSBase20SDKURL(t *testing.T) {
	prefix := "/app/opencodeconsole/opencode"
	out := string(patchJSBase([]byte(oc200SDKSample), prefix))

	if strings.Contains(out, "new URL(t.path,e.baseUrl)") {
		t.Fatalf("SDK 的 new URL(path,baseUrl) 未被改写：%s", out)
	}
	// 必须变成「baseUrl 去尾斜杠 + / + path 去首斜杠」的字符串拼接。
	if !strings.Contains(out, `new URL(String(e.baseUrl).replace(/\/$/,"")`+"+\"/\"+"+`String(t.path).replace(/^\/+/,"")`) {
		t.Fatalf("SDK 地址拼接改写结果不符合预期：%s", out)
	}
	// 结果必须仍是单参数 new URL（拼出来的是绝对地址），否则浏览器会按相对路径解析。
	if !strings.HasPrefix(strings.TrimSpace(out), "let r=new URL(String(e.baseUrl)") {
		t.Fatalf("改写后语法形态不对：%s", out)
	}
}

func TestPatchJSBase20RoutePath(t *testing.T) {
	prefix := "/app/opencodeconsole/opencode"
	out := string(patchJSBase([]byte(oc200PathSample), prefix))

	if strings.Contains(out, "window.location.pathname+window.location.search") {
		t.Fatalf("路由 pathname 未去前缀：%s", out)
	}
	if !strings.Contains(out, `p.slice(`+itoa(len(prefix))+`)`) {
		t.Fatalf("去前缀长度不对：%s", out)
	}
}

// 根挂载（端口直连）必须一个字节都不改：否则 prefix 为空时会写出 `return location.origin+""`。
func TestPatchJSBaseRootMountNoop(t *testing.T) {
	for _, src := range []string{oc200IndexSample, oc200PreloadSample, oc200SDKSample, oc200PathSample} {
		if out := patchJSBase([]byte(src), ""); !bytes.Equal(out, []byte(src)) {
			t.Fatalf("根挂载下不应改写，输入=%s 输出=%s", src, out)
		}
	}
}

// 2.4+ 用基址函数统一处理，patchJSBase 不能再动它的服务地址，否则前缀会被剥两次。
//
// 注意：基址函数本身就有两处前缀 —— `return t?\`<前缀>/${t}\`:\`<前缀>\``，所以
// 原来「前缀只能出现一次」的断言是错的（用例从加进来那天起就一直红着）。真正要守的是
// 「改写结果正好是这个形态，且重复调用不再变化」。
func TestPatchJSBase24Untouched(t *testing.T) {
	src := "let t=``.replace(/^\\/+|\\/+$/g,``);return t?`/${t}`:``}"
	out := string(patchJSBase([]byte(src), "/app/x/opencode"))
	want := "let t=``.replace(/^\\/+|\\/+$/g,``);return t?`/app/x/opencode/${t}`:`/app/x/opencode`}"
	if out != want {
		t.Fatalf("2.4 基址函数改写结果不对：\n got %s\nwant %s", out, want)
	}
	// 幂等：第二次调用必须原样返回。2.2 那套「没有基址函数就补前缀」的分支不能命中，
	// 否则前缀会被补/剥两次。
	if again := string(patchJSBase([]byte(out), "/app/x/opencode")); again != out {
		t.Fatalf("重复改写应保持不变：%s", again)
	}
}

func TestRelaxCSPForInjectedScripts(t *testing.T) {
	prefix := "/app/opencodeconsole/opencode"
	csp := "default-src 'self'; script-src 'self' 'wasm-unsafe-eval' 'sha256-DvjbVLSCqgtwL7bnRLffODAPpW63X4inV+gVnQBZwBw='; style-src 'self' 'unsafe-inline'"

	out := relaxCSPForInjectedScripts(csp, prefix)
	if out == csp {
		t.Fatal("CSP 未追加注入脚本哈希")
	}
	// 原有指令必须原样保留。
	for _, must := range []string{"default-src 'self'", "'wasm-unsafe-eval'", "'sha256-DvjbVLSCqgtwL7bnRLffODAPpW63X4inV+gVnQBZwBw='", "style-src 'self' 'unsafe-inline'"} {
		if !strings.Contains(out, must) {
			t.Fatalf("CSP 丢失原有指令 %q：%s", must, out)
		}
	}
	// 哈希必须落在 script-src 段内，不能跑到后面的指令里。
	seg := out[strings.Index(out, "script-src"):]
	seg = strings.SplitN(seg, ";", 2)[0]
	if strings.Count(seg, "'sha256-") < 3 {
		t.Fatalf("script-src 段内哈希数量不足（应含原有 1 个 + 注入 2 个）：%s", seg)
	}
	// 幂等：重复调用不应重复追加。
	if again := relaxCSPForInjectedScripts(out, prefix); again != out {
		t.Fatalf("CSP 放宽不幂等：%s", again)
	}
}

func TestRelaxCSPNoScriptSrc(t *testing.T) {
	out := relaxCSPForInjectedScripts("default-src 'self'", "/app/x/opencode")
	if !strings.HasPrefix(out, "script-src ") {
		t.Fatalf("缺少 script-src 时应补一条：%s", out)
	}
	if !strings.Contains(out, "default-src 'self'") {
		t.Fatalf("原指令必须保留：%s", out)
	}
}

// 注入的两个内联脚本内容必须与 relaxCSPForInjectedScripts 计算哈希时逐字一致，
// 否则浏览器算出的哈希对不上，CSP 仍会拦。这里用「把注入结果里 inner 取出来再
// 比对哈希是否已被登记」的方式守住这条约束。
func TestInjectedScriptHashMatchesCSP(t *testing.T) {
	prefix := "/app/opencodeconsole/opencode"
	html := injectIntoHTML([]byte("<html><head></head><body></body></html>"), prefix)
	relaxed := relaxCSPForInjectedScripts("script-src 'self'", prefix)

	for _, s := range injectedInlineScripts(string(html)) {
		if len(s) == 0 {
			continue
		}
		h := sha256Base64(s)
		if !strings.Contains(relaxed, "'sha256-"+h+"'") {
			t.Fatalf("注入脚本的哈希未登记进 CSP：%s", h)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func sha256Base64(s string) string {
	return hashSHA256Base64([]byte(s))
}

// injectedInlineScripts 从注入后的页面里取出所有内联脚本内容（<script> 无 src）。
// 用于校验「页面里的实际字节」与「CSP 里登记的哈希」一致 —— 只比对常量的话，
// 一旦 injectIntoHTML 的拼接方式变了（多一个空格、少一个换行），测试仍然会通过，
// 而浏览器算出的哈希已经不同，CSP 会把脚本拦掉。
func injectedInlineScripts(html string) []string {
	var out []string
	rest := html
	for {
		i := strings.Index(rest, "<script")
		if i < 0 {
			return out
		}
		tagEnd := strings.Index(rest[i:], ">")
		if tagEnd < 0 {
			return out
		}
		open := rest[i : i+tagEnd+1]
		body := rest[i+tagEnd+1:]
		closeIdx := strings.Index(body, "</script>")
		if closeIdx < 0 {
			return out
		}
		if !strings.Contains(open, " src=") && !strings.Contains(open, " src=") {
			out = append(out, body[:closeIdx])
		}
		rest = body[closeIdx+len("</script>"):]
	}
}
