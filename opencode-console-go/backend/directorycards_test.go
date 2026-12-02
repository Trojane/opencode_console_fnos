package main

import "testing"

// TestNewDirectoryCard 同路径可以有多张卡，所以每张卡必须有独立 id：
// 前端 v-for 的 key 与「移除这一张」都靠它，不能拿 path 当标识。
func TestNewDirectoryCard(t *testing.T) {
	const p = "/vol1/1000/workspace"
	a := newDirectoryCard(p)
	b := newDirectoryCard(p)
	if a.Path != p || b.Path != p {
		t.Errorf("path not preserved: %q %q", a.Path, b.Path)
	}
	if a.ID == "" || b.ID == "" {
		t.Fatal("card id must not be empty")
	}
	if a.ID == b.ID {
		t.Errorf("two cards on the same path must have distinct ids: %q", a.ID)
	}
}

func TestCardPaths(t *testing.T) {
	cards := []DirectoryCard{
		{ID: "1", Path: "/vol1/a"},
		{ID: "2", Path: "/vol1/b"},
		// 同一路径两张卡：cardPaths 保留重复，交给前端各画一张。
		{ID: "3", Path: "/vol1/a"},
	}
	got := cardPaths(cards)
	want := []string{"/vol1/a", "/vol1/b", "/vol1/a"}
	if len(got) != len(want) {
		t.Fatalf("cardPaths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("cardPaths[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if p := cardPaths(nil); p == nil || len(p) != 0 {
		t.Errorf("cardPaths(nil) = %v, want empty non-nil slice", p)
	}
}

func TestCardsHavePath(t *testing.T) {
	cards := []DirectoryCard{
		{ID: "1", Path: "/vol1/1000/workspace"},
		{ID: "2", Path: "/vol1/1000/project"},
	}
	if !cardsHavePath(cards, "/vol1/1000/workspace/") {
		t.Error("trailing slash should be found")
	}
	if cardsHavePath(cards, "/vol1/1000/other") {
		t.Error("unknown path must not be found")
	}
	if cardsHavePath(nil, "/vol1/1000/workspace") {
		t.Error("nil cards must report false")
	}
	if cardsHavePath(cards, "") {
		t.Error("empty path must not match")
	}
}

// TestFindCardIndex 移除卡片必须按 id 定位：同一路径多张卡时按 path 删会删错。
func TestFindCardIndex(t *testing.T) {
	cards := []DirectoryCard{
		{ID: "a", Path: "/vol1/1000/workspace"},
		{ID: "b", Path: "/vol1/1000/workspace"},
		{ID: "c", Path: "/vol1/1000/project"},
	}

	if got := findCardIndex(cards, "b", "/vol1/1000/workspace"); got != 1 {
		t.Errorf("by id = %d, want 1", got)
	}
	if got := findCardIndex(cards, "c", ""); got != 2 {
		t.Errorf("by id, no path = %d, want 2", got)
	}
	// id 找不到时不退回 path：否则「移除已删除的卡」会误删同路径的另一张。
	if got := findCardIndex(cards, "missing", "/vol1/1000/workspace"); got != -1 {
		t.Errorf("unknown id = %d, want -1", got)
	}
	// 老前端只传 path：退回第一张。
	if got := findCardIndex(cards, "", "/vol1/1000/workspace/"); got != 0 {
		t.Errorf("by path = %d, want 0", got)
	}
	if got := findCardIndex(cards, "", "/vol1/nope"); got != -1 {
		t.Errorf("unknown path = %d, want -1", got)
	}
	if got := findCardIndex(cards, "", ""); got != -1 {
		t.Errorf("empty id and path = %d, want -1", got)
	}
	if got := findCardIndex(nil, "a", "/vol1/1000/workspace"); got != -1 {
		t.Errorf("nil cards = %d, want -1", got)
	}
}

func TestSamePath(t *testing.T) {
	if !samePath("/vol1/1000/workspace/", "/vol1/1000/workspace") {
		t.Error("trailing slash should compare equal")
	}
	if samePath("/vol1/1000/workspace", "/vol1/1000/workspace2") {
		t.Error("different dirs must not compare equal")
	}
	if samePath("", "/vol1") {
		t.Error("empty path must not compare equal to anything")
	}
}

// TestContainsDir 覆盖迁移用的判定：1.0.21–1.0.24 记下的旧备份授权不该迁成卡片。
func TestContainsDir(t *testing.T) {
	list := []string{"/vol1/1000/workspace", "/vol2/data"}
	if !containsDir(list, "/vol1/1000/workspace/") {
		t.Error("trailing slash should be found")
	}
	if containsDir(list, "/vol1/1000/other") {
		t.Error("unknown dir must not be found")
	}
	if containsDir(nil, "/vol1/1000/workspace") {
		t.Error("nil list must report false")
	}
	if containsDir(list, "") {
		t.Error("empty dir must not match")
	}
}
