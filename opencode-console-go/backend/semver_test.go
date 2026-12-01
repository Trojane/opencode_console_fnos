package main

// semver_test.go —— 迷你 SemVer 实现的测试。
//
// 这套解析现在只有一个用途：providers.go 的 styleFromVersion 用它判断
// 「这个 opencode 版本该写新包名（>= 2.2.0）还是旧的 aisdk 包名」。
// semverSatisfies / expandRangeSet 等 npm 范围逻辑目前没有调用方（插件系统
// 已在 1.0.8 移除），但仍然保留实现，因此一并锁住行为，避免以后重新启用时踩坑。

import "testing"

func TestParseSemVersion(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		ver  semVersion
	}{
		{"1.2.3", true, semVersion{major: 1, minor: 2, patch: 3}},
		{"v1.2.3", true, semVersion{major: 1, minor: 2, patch: 3}},
		{"=1.2.3", true, semVersion{major: 1, minor: 2, patch: 3}},
		{"1.2.3+build.5", true, semVersion{major: 1, minor: 2, patch: 3}},
		{"1.2.3-rc.1", true, semVersion{major: 1, minor: 2, patch: 3, pre: []string{"rc", "1"}}},
		{"1.2", false, semVersion{}},
		{"1", false, semVersion{}},
		{"", false, semVersion{}},
		{"a.b.c", false, semVersion{}},
	}
	for _, c := range cases {
		got, ok := parseSemVersion(c.in)
		if ok != c.ok {
			t.Errorf("parseSemVersion(%q) ok = %v，期望 %v", c.in, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if got.major != c.ver.major || got.minor != c.ver.minor || got.patch != c.ver.patch {
			t.Errorf("parseSemVersion(%q) = %d.%d.%d", c.in, got.major, got.minor, got.patch)
		}
		if len(got.pre) != len(c.ver.pre) {
			t.Errorf("parseSemVersion(%q) pre = %v，期望 %v", c.in, got.pre, c.ver.pre)
		}
	}
}

func TestCompareSemVersion(t *testing.T) {
	mustParse := func(s string) semVersion {
		v, ok := parseSemVersion(s)
		if !ok {
			t.Fatalf("parseSemVersion(%q) 失败", s)
		}
		return v
	}
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.2.0", "1.10.0", -1},
		{"2.0.0", "1.9.9", 1},
		{"1.0.0", "1.0.0-alpha", 1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.2", -1},
		{"1.0.0-alpha.2", "1.0.0-alpha.10", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1}, // 短的是长的前缀，更小
		{"1.0.0-1", "1.0.0-alpha", -1},       // 数字标识符 < 字母
	}
	for _, c := range cases {
		if got := compareSemVersion(mustParse(c.a), mustParse(c.b)); got != c.want {
			t.Errorf("compareSemVersion(%q,%q) = %d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

// styleFromVersion 是 semver 目前在线上唯一的调用点：2.2.0 起写新包名。
// （providers_test.go 里已有基础用例，这里补边界与异常输入。）
func TestStyleFromVersionBoundaries(t *testing.T) {
	cases := []struct {
		version string
		want    string
	}{
		{"2.2.0", providerStyleNative},
		{"2.2.1", providerStyleNative},
		{"2.10.0", providerStyleNative},
		{"3.0.0", providerStyleNative},
		{"v2.2.0", providerStyleNative},
		{"2.1.99", providerStyleAISDK},
		{"2.0.3", providerStyleAISDK},
		{"1.9.0", providerStyleAISDK},
		{"2.2.0-rc.1", providerStyleAISDK}, // 预发布低于同版本稳定版
		{"", ""},                          // 解析失败返回空串，由调用方兜底
		{"not-a-version", ""},
	}
	for _, c := range cases {
		if got := styleFromVersion(c.version); got != c.want {
			t.Errorf("styleFromVersion(%q) = %q，期望 %q", c.version, got, c.want)
		}
	}
}

// --- npm 范围（当前无调用方，保留行为） ---

func TestSemverSatisfies(t *testing.T) {
	cases := []struct {
		version, rng string
		satisfied    bool
		supported    bool
	}{
		// 精确与比较符
		{"1.2.3", "1.2.3", true, true},
		{"1.2.4", "1.2.3", false, true},
		{"1.2.3", ">=1.0.0", true, true},
		{"1.2.3", ">1.2.3", false, true},
		{"1.2.3", "<=1.2.3", true, true},
		// 脱字符 / 波浪号
		{"1.9.0", "^1.2.3", true, true},
		{"2.0.0", "^1.2.3", false, true},
		{"1.2.9", "~1.2.3", true, true},
		{"1.3.0", "~1.2.3", false, true},
		// 通配与部分版本
		{"5.0.0", "*", true, true},
		{"1.5.0", "1", true, true},
		{"2.0.0", "1", false, true},
		{"1.2.9", "1.2", true, true},
		// OR 与连字符
		{"2.5.0", "1.x || >=2.0.0", true, true},
		{"1.5.0", "1.2.3 - 1.6.0", true, true},
		{"1.7.0", "1.2.3 - 1.6.0", false, true},
		// 空范围：node-semver 视为不满足
		{"1.0.0", "", false, true},
		// 无效范围 / 无效版本
		{"1.0.0", "1.x.3", false, false},
		{"not-a-version", "^1.0.0", false, false},
	}
	for _, c := range cases {
		satisfied, supported := semverSatisfies(c.version, c.rng)
		if satisfied != c.satisfied || supported != c.supported {
			t.Errorf("semverSatisfies(%q,%q) = (%v,%v)，期望 (%v,%v)",
				c.version, c.rng, satisfied, supported, c.satisfied, c.supported)
		}
	}
}
