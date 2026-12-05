package main

// proxy_rewrite_test.go —— 子路径部署的纯函数测试：HTML/JS 路径改写、注入脚本与 CSP、
// 挂载前缀换算。这些函数决定「网关子路径下页面能不能打开」，改动代价极高（白屏），
// 但都不需要起服务，可以直接用样例字符串断言。

import (
	"strings"
	"testing"
)

const testPrefix = "/app/opencodeconsole/opencode"

// --- rewriteAbsPaths ---

func TestRewriteAbsPathsAddsPrefix(t *testing.T) {
	in := `<link rel="stylesheet" href="/_assets/a.css"><script src="/_assets/b.js"></script>`
	out := rewriteAbsPaths(in, testPrefix)

	for _, want := range []string{
		`href="` + testPrefix + `/_assets/a.css"`,
		`src="` + testPrefix + `/_assets/b.js"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺少 %q：%s", want, out)
		}
	}
}

func TestRewriteAbsPathsKeepsProtocolRelative(t *testing.T) {
	in := `<script src="//cdn.example.com/x.js"></script>`
	out := rewriteAbsPaths(in, testPrefix)
	if out != in {
		t.Fatalf("协议相对地址被改写：%s", out)
	}
}

// 多次注入不能把前缀叠成 /p/p/...。
func TestRewriteAbsPathsIdempotent(t *testing.T) {
	in := `<link href="/_assets/a.css">`
	once := rewriteAbsPaths(in, testPrefix)
	twice := rewriteAbsPaths(once, testPrefix)
	if once != twice {
		t.Fatalf("重复注入叠加了前缀：%s -> %s", once, twice)
	}
}

func TestRewriteAbsPathsRootMountUntouched(t *testing.T) {
	// prefix 为空时调用方不会走到这里（injectIntoHTML 里判断过），但函数本身
	// 也不应凭空加前缀 —— 加空串等于原样。
	in := `<link href="/_assets/a.css">`
	if out := rewriteAbsPaths(in, ""); out != in {
		t.Fatalf("空前缀改写了内容：%s", out)
	}
}

// --- prefixShim ---

func TestPrefixShimEmptyPrefix(t *testing.T) {
	if got := prefixShim(""); got != "" {
		t.Fatalf("根挂载不该注入兜底脚本，得到 %q", got)
	}
}

func TestPrefixShimCarriesPrefix(t *testing.T) {
	shim := prefixShim(testPrefix)
	if !strings.HasPrefix(shim, "<script>") || !strings.HasSuffix(shim, "</script>") {
		t.Fatalf("兜底脚本不是单个 script 标签：%.80s", shim)
	}
	if !strings.Contains(shim, `"`+testPrefix+`"`) {
		t.Fatalf("兜底脚本里没有挂载前缀：%.120s", shim)
	}
}

// opencode 2.4.4 用 setAttribute / img.src 直写 /_assets/*.svg，绕过 fetch 与
// link/script 的 MutationObserver。这里锁住兜底钩子，避免以后重构时又只留下
// fetch/XHR 包装。
func TestPrefixShimPatchesDOMResourceAttributes(t *testing.T) {
	shim := prefixShim(testPrefix)
	for _, want := range []string{
		"Element.prototype.setAttribute",
		"Element.prototype.setAttributeNS",
		"HTMLImageElement.prototype",
		"RES_ATTR",
		`tag!=="USE"`,
		"window.open=function",
		`"Worker","SharedWorker"`,
	} {
		if !strings.Contains(shim, want) {
			t.Fatalf("DOM 资源属性兜底缺少 %q", want)
		}
	}
}

// --- hashSHA256Base64 / relaxCSPForInjectedScripts ---

func TestHashSHA256Base64Empty(t *testing.T) {
	const want = "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
	if got := hashSHA256Base64(nil); got != want {
		t.Fatalf("空串哈希 = %q，期望 %q", got, want)
	}
}

func TestRelaxCSPEmptyStaysEmpty(t *testing.T) {
	if got := relaxCSPForInjectedScripts("", testPrefix); got != "" {
		t.Fatalf("空 CSP 应原样返回，得到 %q", got)
	}
}

// 原有策略必须原样保留（不放宽 unsafe-inline、不删指令），只追加两个哈希。
func TestRelaxCSPAppendsHashes(t *testing.T) {
	const in = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'"
	out := relaxCSPForInjectedScripts(in, testPrefix)

	if !strings.Contains(out, "script-src 'self' 'wasm-unsafe-eval'") {
		t.Fatalf("原有 script-src 被改动：%s", out)
	}
	if !strings.Contains(out, "style-src 'self'") {
		t.Fatalf("其它指令被丢掉：%s", out)
	}
	for _, h := range []string{
		"'sha256-" + hashSHA256Base64([]byte(bootstrapScript)) + "'",
		"'sha256-" + hashSHA256Base64([]byte(prefixShimInner(testPrefix))) + "'",
	} {
		if !strings.Contains(out, h) {
			t.Fatalf("缺少哈希 %s：%s", h, out)
		}
	}
	if strings.Contains(out, "unsafe-inline") {
		t.Fatalf("不应放宽到 unsafe-inline：%s", out)
	}
}

func TestRelaxCSPIdempotent(t *testing.T) {
	const in = "script-src 'self'"
	once := relaxCSPForInjectedScripts(in, testPrefix)
	twice := relaxCSPForInjectedScripts(once, testPrefix)
	if once != twice {
		t.Fatalf("重复放宽叠加了哈希：\n%s\n%s", once, twice)
	}
}

func TestRelaxCSPWithoutScriptSrc(t *testing.T) {
	out := relaxCSPForInjectedScripts("default-src 'self'", testPrefix)
	if !strings.HasPrefix(out, "script-src 'self' ") {
		t.Fatalf("没有 script-src 时应补在最前面：%s", out)
	}
	if !strings.Contains(out, "default-src 'self'") {
		t.Fatalf("原有指令被丢掉：%s", out)
	}
}

// prefixShimInner 复刻 relaxCSPForInjectedScripts 内部对 shim 的裁剪（去掉首尾标签），
// 让测试能算出它期望的哈希。
func prefixShimInner(prefix string) string {
	shim := prefixShim(prefix)
	if i := strings.Index(shim, ">"); i >= 0 {
		shim = shim[i+1:]
	}
	return strings.TrimSuffix(shim, "</script>")
}

// --- injectIntoHTML ---

func TestInjectIntoHTMLAfterHead(t *testing.T) {
	body := []byte(`<html><head><meta charset="utf-8"></head><body>x</body></html>`)
	out := string(injectIntoHTML(body, ""))

	if !strings.Contains(out, "<script>"+bootstrapScript+"</script>") {
		t.Fatal("引导脚本没注入")
	}
	// 必须落在 <head> 之后、</head> 之前。
	headEnd := strings.Index(out, "</head>")
	scriptAt := strings.Index(out, "<script>"+bootstrapScript+"</script>")
	if scriptAt < 0 || scriptAt > headEnd {
		t.Fatalf("引导脚本位置不对：%d vs </head> %d", scriptAt, headEnd)
	}
	if strings.Contains(out, prefixShim(testPrefix)) {
		t.Fatal("根挂载不该注入兜底脚本")
	}
}

func TestInjectIntoHTMLWithoutHead(t *testing.T) {
	body := []byte(`<html><body>x</body></html>`)
	out := string(injectIntoHTML(body, ""))
	if !strings.HasPrefix(out, "<style>") {
		t.Fatalf("没有 <head> 时应注入到最前面：%.80s", out)
	}
}

func TestInjectIntoHTMLSubPath(t *testing.T) {
	body := []byte(`<html><head><link href="/_assets/a.css"><style>.x{background:url(/img/b.png)}</style></head></html>`)
	out := string(injectIntoHTML(body, testPrefix))

	if !strings.Contains(out, `href="`+testPrefix+`/_assets/a.css"`) {
		t.Fatalf("HTML 绝对路径未补前缀：%s", out)
	}
	if !strings.Contains(out, "url("+testPrefix+"/img/b.png)") {
		t.Fatalf("内联样式里的 url(/…) 未补前缀：%s", out)
	}
	if !strings.Contains(out, prefixShim(testPrefix)) {
		t.Fatal("子路径下没有注入兜底脚本")
	}
}

// --- safeRefreshURI ---

func TestSafeRefreshURI(t *testing.T) {
	cases := []struct {
		uri  string
		safe bool
	}{
		{"/", true},
		{"/api/x", true},
		{"//evil.com/", false},
		{"/\\evil.com", false},
		{"https://evil.com", false},
		{"", false},
		{"relative", false},
	}
	for _, c := range cases {
		if got := safeRefreshURI(c.uri); got != c.safe {
			t.Errorf("safeRefreshURI(%q) = %v，期望 %v", c.uri, got, c.safe)
		}
	}
}

// --- proxyMount ---

func TestProxyMountRoot(t *testing.T) {
	for _, base := range []string{"", "/", "   "} {
		m := newProxyMount(base)
		if !m.root() {
			t.Fatalf("newProxyMount(%q) 应是根挂载", base)
		}
		if m.dir() != "/" {
			t.Fatalf("根挂载 dir = %q", m.dir())
		}
		if got := m.join("/_login"); got != "/_login" {
			t.Fatalf("根挂载 join = %q", got)
		}
		if got, ok := m.strip("/api/x"); !ok || got != "/api/x" {
			t.Fatalf("根挂载 strip = (%q,%v)", got, ok)
		}
	}
}

func TestProxyMountSubPath(t *testing.T) {
	m := newProxyMount("app/opencodeconsole/opencode/") // 补前导斜杠、去尾斜杠
	if m.root() {
		t.Fatal("应识别为子路径挂载")
	}
	if m.dir() != testPrefix+"/" {
		t.Fatalf("dir = %q", m.dir())
	}
	if got := m.join("/_login"); got != testPrefix+"/_login" {
		t.Fatalf("join = %q", got)
	}
	if got := m.joinURI("/api/x?a=1"); got != testPrefix+"/api/x?a=1" {
		t.Fatalf("joinURI = %q", got)
	}
	// 非绝对路径退回挂载目录。
	if got := m.joinURI("api/x"); got != testPrefix+"/" {
		t.Fatalf("joinURI(相对路径) = %q", got)
	}
}

func TestProxyMountStrip(t *testing.T) {
	m := newProxyMount(testPrefix)
	cases := []struct {
		path string
		want string
		ok   bool
	}{
		{testPrefix, "", true},        // 挂载点本身但缺尾斜杠
		{testPrefix + "/", "/", true}, // 挂载根
		{testPrefix + "/api/event", "/api/event", true},
		{testPrefix + "x/api", "", false}, // 只是前缀相同的兄弟路径
		{"/app/other/opencode/api", "", false},
	}
	for _, c := range cases {
		got, ok := m.strip(c.path)
		if got != c.want || ok != c.ok {
			t.Errorf("strip(%q) = (%q,%v)，期望 (%q,%v)", c.path, got, ok, c.want, c.ok)
		}
	}
}
