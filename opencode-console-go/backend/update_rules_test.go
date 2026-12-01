package main

// update_rules_test.go —— 版本比较、备份文件命名与路径归属判定的纯函数测试。
//
// 这几条规则出错的表现都很隐蔽：版本比较错 → 明明有新版本却提示「已是最新」；
// 备份命名认错 → 30 天清理删掉用户手工放的文件（或留下垃圾）；
// 路径归属判错 → 恢复备份时把文件写到目录外（tar 路径穿越）。

import (
	"path/filepath"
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

// --- 更新日志来源（仓库 / tag 映射） ---
//
// 这两条是「点版本号看更新详情」失败的根因：仓库从 deepseek-ai/deepseek-opencode
// 搬到 anomalyco/opencode，tag 前缀也从 `opencode-v` 变成了裸 `v`。写死成测试，
// 免得下次仓库再搬时又只有用户点开弹窗才发现。

func TestOpencodeReleaseRepo(t *testing.T) {
	if opencodeReleaseRepo.owner != "anomalyco" || opencodeReleaseRepo.name != "opencode" {
		t.Fatalf("release 仓库 = %s/%s，期望 anomalyco/opencode",
			opencodeReleaseRepo.owner, opencodeReleaseRepo.name)
	}
}

func TestOpencodeReleaseTag(t *testing.T) {
	cases := map[string]string{
		"2.4.2": "v2.4.2",
		"2.0.3": "v2.0.3",
	}
	for in, want := range cases {
		if got := opencodeReleaseTag(in); got != want {
			t.Errorf("opencodeReleaseTag(%q) = %q，期望 %q", in, got, want)
		}
	}
	// tag 前缀必须与索引侧 TrimPrefix 用的同一个函数一致（fetchAll 用 ix.tag("") 取前缀）。
	if prefix := opencodeReleaseTag(""); prefix != "v" {
		t.Fatalf("tag 前缀 = %q，期望 %q", prefix, "v")
	}
}
