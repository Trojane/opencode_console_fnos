package main

// update_rules_test.go —— 版本比较、备份文件命名与路径归属判定的纯函数测试。
//
// 这几条规则出错的表现都很隐蔽：版本比较错 → 明明有新版本却提示「已是最新」；
// 备份命名认错 → 30 天清理删掉用户手工放的文件（或留下垃圾）；
// 路径归属判错 → 恢复备份时把文件写到目录外（tar 路径穿越）。

import (
	"path/filepath"
	"strings"
	"testing"
)

// --- splitVersion / compareVersion ---

func TestSplitVersion(t *testing.T) {
	cases := []struct {
		in   string
		nums []int
		pre  string
	}{
		{"1.0.1", []int{1, 0, 1}, ""},
		{"0.1.2-alpha.5", []int{0, 1, 2}, "alpha.5"},
		{"2", []int{2}, ""},
		{"", []int{0}, ""}, // strconv.Atoi("") 失败返回 0
	}
	for _, c := range cases {
		nums, pre := splitVersion(c.in)
		if pre != c.pre || len(nums) != len(c.nums) {
			t.Errorf("splitVersion(%q) = (%v,%q)，期望 (%v,%q)", c.in, nums, pre, c.nums, c.pre)
			continue
		}
		for i := range nums {
			if nums[i] != c.nums[i] {
				t.Errorf("splitVersion(%q) 第 %d 段 = %d，期望 %d", c.in, i, nums[i], c.nums[i])
			}
		}
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.0.1", "1.0.0", 1},
		{"1.2", "1.10", -1},   // 按数值比较，不按字典序
		{"2.0.0", "1.99.99", 1},
		{"1.0.0", "1.0.0-alpha", 1},  // 稳定版高于预发布
		{"1.0.0-alpha", "1.0.0", -1},
		{"1.0.0-alpha.2", "1.0.0-alpha.10", -1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-rc.1", "1.0.0-rc.1", 0},
	}
	for _, c := range cases {
		if got := compareVersion(c.a, c.b); got != c.want {
			t.Errorf("compareVersion(%q,%q) = %d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

// compareVersion 必须是个严格弱序：反对称且可传递，否则 sort 结果不稳定。
func TestCompareVersionAntisymmetric(t *testing.T) {
	versions := []string{"0.0.1", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0", "1.0.1", "2.0.0"}
	for _, a := range versions {
		for _, b := range versions {
			ab, ba := compareVersion(a, b), compareVersion(b, a)
			if ab != -ba {
				t.Errorf("compareVersion(%q,%q)=%d 与反向 %d 不互反", a, b, ab, ba)
			}
		}
	}
}

// --- isBackupFile / isBackupArtifact ---

func TestIsBackupFile(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		want   bool
	}{
		{"opencode-data-2.0.1-20260903154421.tar.gz", "opencode-data-", true},
		{"opencode-2.0.1-20260903154421.tar.gz", "opencode-", true},
		{"server-1.0.0-20260101000000.tar.gz", "server-", true},
		// 时间戳必须是 14 位数字
		{"opencode-data-2.0.1-2026090315442.tar.gz", "opencode-data-", false},
		{"opencode-data-2.0.1-202609031544211.tar.gz", "opencode-data-", false},
		// 时间戳里不能有非数字
		{"opencode-data-2.0.1-2026ab03154421.tar.gz", "opencode-data-", false},
		// 前缀必须匹配
		{"server-2.0.1-20260903154421.tar.gz", "opencode-data-", false},
		// 中途半成品不是备份文件
		{"opencode-data-2.0.1-20260903154421.tar.gz.part", "opencode-data-", false},
		// 用户自己的文件
		{"notes.txt", "opencode-data-", false},
		{"opencode-data.tar.gz", "opencode-data-", false},
	}
	for _, c := range cases {
		if got := isBackupFile(c.name, c.prefix); got != c.want {
			t.Errorf("isBackupFile(%q,%q) = %v，期望 %v", c.name, c.prefix, got, c.want)
		}
	}
}

func TestIsBackupArtifact(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"opencode-data-2.0.1-20260903154421.tar.gz", true},
		{"opencode-data-2.0.1-20260903154421.tar.gz.part", true}, // 打包中途
		{"opencode-2.0.1-20260903154421.tar.gz", false},          // 旧版备份不迁移
		{"server-1.0.0-20260101000000.tar.gz", false},
		{"user-file.tar.gz", false},
	}
	for _, c := range cases {
		if got := isBackupArtifact(c.name); got != c.want {
			t.Errorf("isBackupArtifact(%q) = %v，期望 %v", c.name, got, c.want)
		}
	}
}

// --- pathInside / linkInside ---

func TestPathInside(t *testing.T) {
	// 用临时目录拿真实绝对路径，Windows / Linux 都成立。
	root := filepath.Join(t.TempDir(), "backup")
	cases := []struct {
		p    string
		want bool
	}{
		{root, true},
		{filepath.Join(root, "a.tar.gz"), true},
		{filepath.Join(root, "sub", "a.tar.gz"), true},
		// 前缀相同但是兄弟目录
		{root + "-old", false},
		{filepath.Dir(root), false},
	}
	for _, c := range cases {
		if got := pathInside(c.p, root); got != c.want {
			t.Errorf("pathInside(%q,%q) = %v，期望 %v", c.p, root, got, c.want)
		}
	}
}

func TestLinkInside(t *testing.T) {
	root := filepath.Join(t.TempDir(), "opencode")
	dir := filepath.Join(root, "sub")
	outside := filepath.Join(t.TempDir(), "passwd")

	cases := []struct {
		name     string
		linkname string
		want     bool
	}{
		{"空 linkname", "", false},
		{"相对路径留在目录内", filepath.Join("..", "other", "file"), true},
		{"相对路径逃出根", filepath.Join("..", "..", "etc", "passwd"), false},
		{"绝对路径在根内", filepath.Join(root, "x"), true},
		{"绝对路径逃出根", outside, false},
	}
	for _, c := range cases {
		if got := linkInside(root, dir, c.linkname); got != c.want {
			t.Errorf("%s：linkInside(%q) = %v，期望 %v", c.name, c.linkname, got, c.want)
		}
	}
}

// --- stripHTMLToText / splitBilingualNotes / stripNotesNav ---

func TestStripHTMLToText(t *testing.T) {
	in := "<h2>新增功能</h2><ul><li>修好了 A</li><li>改好了 B</li></ul><p>最后一行 &amp; 收尾</p>"
	out := stripHTMLToText(in)

	for _, want := range []string{"新增功能", "• 修好了 A", "• 改好了 B", "最后一行 & 收尾"} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺少 %q：%q", want, out)
		}
	}
	if strings.Contains(out, "<") {
		t.Fatalf("标签没去干净：%q", out)
	}
	// 连续空行折叠成一个空行
	if strings.Contains(out, "\n\n\n") {
		t.Fatalf("空行没归一化：%q", out)
	}
}

func TestSplitBilingualNotesBoth(t *testing.T) {
	body := `<h2 id="cn-新增">新增</h2><p>中文正文</p><h2 id="en-new">New</h2><p>English body</p>`
	cn, en := splitBilingualNotes(body)

	if !strings.Contains(cn, "中文正文") || strings.Contains(cn, "English body") {
		t.Fatalf("中文块切分错误：%q", cn)
	}
	if !strings.Contains(en, "English body") || strings.Contains(en, "中文正文") {
		t.Fatalf("英文块切分错误：%q", en)
	}
}

func TestSplitBilingualNotesOnlyChinese(t *testing.T) {
	body := `<h2 id="cn-新增">新增</h2><p>只有中文</p>`
	cn, en := splitBilingualNotes(body)
	if !strings.Contains(cn, "只有中文") {
		t.Fatalf("中文块 = %q", cn)
	}
	if en != "" {
		t.Fatalf("英文块应留空（前端回退中文），得到 %q", en)
	}
}

func TestSplitBilingualNotesNoAnchor(t *testing.T) {
	body := "<p>没有语言锚点的旧正文</p>"
	cn, en := splitBilingualNotes(body)
	if !strings.Contains(cn, "没有语言锚点的旧正文") {
		t.Fatalf("无锚点时应整段当中文：%q", cn)
	}
	if en != "" {
		t.Fatalf("英文块应为空：%q", en)
	}
}

func TestSplitBilingualNotesEmpty(t *testing.T) {
	cn, en := splitBilingualNotes("   ")
	if cn != "" || en != "" {
		t.Fatalf("空正文应返回两个空串，得到 (%q,%q)", cn, en)
	}
}

func TestStripNotesNav(t *testing.T) {
	in := "[中文](#chinese) | [English](#english)\n正文第一行\n正文第二行"
	out := stripNotesNav(in)

	if strings.HasPrefix(out, "[中文]") {
		t.Fatalf("语言导航行没去掉：%q", out)
	}
	if !strings.HasPrefix(out, "正文第一行") {
		t.Fatalf("正文首行丢了：%q", out)
	}
	// 没有导航行时原样返回
	if got := stripNotesNav("正文"); got != "正文" {
		t.Fatalf("无导航行时被改动：%q", got)
	}
}
