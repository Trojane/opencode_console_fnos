package main

import (
	"fmt"
	"testing"
)

// mkEntries 构造一份已按「非 Deprecated 在前、版本号降序」排好的列表，模拟 snapshot 的输出。
func mkEntries(versions []string, installed map[string]bool, active string) []OpencodeVersionEntry {
	out := make([]OpencodeVersionEntry, 0, len(versions))
	for _, v := range versions {
		out = append(out, OpencodeVersionEntry{
			Version:    v,
			Installed:  installed[v],
			Active:     active != "" && v == active,
			Deprecated: compareVersion(v, opencodeMinVersion) < 0,
		})
	}
	return out
}

func versionsOf(list []OpencodeVersionEntry) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.Version)
	}
	return out
}

// TestLimitVersionsKeepsNewest 覆盖主路径：版本很多时只留最新 15 个。
func TestLimitVersionsKeepsNewest(t *testing.T) {
	var all []string
	for i := 40; i >= 1; i-- {
		all = append(all, fmt.Sprintf("2.%d.0", i))
	}
	list := mkEntries(all, nil, "")
	got := limitVersions(list, 15)
	if len(got) != 15 {
		t.Fatalf("kept %d versions, want 15", len(got))
	}
	if got[0].Version != "2.40.0" || got[14].Version != "2.26.0" {
		t.Fatalf("unexpected window: %v", versionsOf(got))
	}
}

// TestLimitVersionsKeepsInstalledAndActive 覆盖保留集：已安装的旧版与正在使用的版本
// 即使不在最新 15 个里也必须留下，否则用户看不到也没法删。
func TestLimitVersionsKeepsInstalledAndActive(t *testing.T) {
	var all []string
	for i := 40; i >= 1; i-- {
		all = append(all, fmt.Sprintf("2.%d.0", i))
	}
	list := mkEntries(all, map[string]bool{"2.3.0": true, "2.5.0": true}, "2.4.0")
	got := limitVersions(list, 15)

	want := map[string]bool{"2.3.0": true, "2.4.0": true, "2.5.0": true}
	seen := map[string]bool{}
	for _, e := range got {
		seen[e.Version] = true
	}
	for v := range want {
		if !seen[v] {
			t.Fatalf("%s was dropped from the list: %v", v, versionsOf(got))
		}
	}
	// 2.5.0 / 2.4.0 / 2.3.0 都不在最新 15 个里（窗口到 2.26.0 为止），三个全部额外保留，
	// 因此总数是 15 + 3 = 18。
	if len(got) != 18 {
		t.Fatalf("kept %d versions, want 18: %v", len(got), versionsOf(got))
	}
	// 顺序必须保持「版本号降序」，被保留的旧版自然落到后面。
	for i := 1; i < len(got); i++ {
		if compareVersion(got[i-1].Version, got[i].Version) <= 0 {
			t.Fatalf("order broken at %d: %v", i, versionsOf(got))
		}
	}
}

// TestLimitVersionsDeprecatedNotCounted 覆盖 Deprecated 的旧版：它们不占 15 个名额，
// 但已安装的仍然要显示（沉在底部）。
func TestLimitVersionsDeprecatedNotCounted(t *testing.T) {
	all := []string{}
	for i := 40; i >= 20; i-- {
		all = append(all, fmt.Sprintf("2.%d.0", i))
	}
	// 低于 2.0.3 的旧版，已安装：只应作为 Installed 保留，不占名额。
	all = append(all, "2.0.2", "2.0.1")
	list := mkEntries(all, map[string]bool{"2.0.2": true}, "")
	got := limitVersions(list, 15)

	if len(got) != 16 {
		t.Fatalf("kept %d versions, want 16 (15 newest + 1 installed deprecated): %v", len(got), versionsOf(got))
	}
	last := got[len(got)-1]
	if last.Version != "2.0.2" || !last.Deprecated || !last.Installed {
		t.Fatalf("deprecated installed version should stay last, got %+v", last)
	}
	// 未安装的 2.0.1 应被丢掉。
	for _, e := range got {
		if e.Version == "2.0.1" {
			t.Fatalf("2.0.1 should be dropped: %v", versionsOf(got))
		}
	}
}

// TestLimitVersionsShortList 覆盖版本本来就不多的情况：原样返回。
func TestLimitVersionsShortList(t *testing.T) {
	list := mkEntries([]string{"2.4.3", "2.4.2", "2.4.1"}, nil, "2.4.3")
	got := limitVersions(list, 15)
	if len(got) != 3 {
		t.Fatalf("kept %d versions, want 3", len(got))
	}
}
