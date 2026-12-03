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

// TestPathsOverlap 覆盖「添加工作目录卡」的父子判断：只拦祖先/后代，不拦相等
// （相等路径仍按旧行为允许多张卡）。
func TestPathsOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"/vol1/a", "/vol1/a/b", true},
		{"/vol1/a/b", "/vol1/a", true},
		{"/vol1/a/", "/vol1/a/b/", true},
		{"/vol1/a", "/vol1/ab", false},
		{"/vol1/a", "/vol1/a", false},
		{"/", "/vol1", true},
		{"", "/vol1", false},
		{"/vol1/a", "", false},
	}
	for _, c := range cases {
		if got := pathsOverlap(c.a, c.b); got != c.want {
			t.Errorf("pathsOverlap(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestFindOverlappingCard(t *testing.T) {
	cards := []DirectoryCard{
		{ID: "1", Path: "/vol1/a"},
		{ID: "2", Path: "/vol2/b"},
	}
	if got, ok := findOverlappingCard(cards, "/vol1/a/b"); !ok || got.ID != "1" {
		t.Errorf("child should overlap card 1, got %+v ok=%v", got, ok)
	}
	if got, ok := findOverlappingCard(cards, "/vol1"); !ok || got.ID != "1" {
		t.Errorf("parent should overlap card 1, got %+v ok=%v", got, ok)
	}
	if _, ok := findOverlappingCard(cards, "/vol1/ab"); ok {
		t.Error("sibling prefix /vol1/ab must not overlap /vol1/a")
	}
	if _, ok := findOverlappingCard(cards, "/vol1/a"); ok {
		t.Error("same path must remain allowed (duplicate cards)")
	}
}

// TestPathNeededByProtected 覆盖「移除卡片后是否还要保留平台授权」的判定：
// 保护路径等于授权路径、或位于授权路径之下，都要保留；保护路径是父目录时
// 不算 —— 父卡片已经覆盖子目录，子目录的独立授权可以撤销。
func TestPathNeededByProtected(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		protected []string
		want      bool
	}{
		{"exact", "/vol1/1000/workspace", []string{"/vol1/1000/workspace"}, true},
		{"trailing slash", "/vol1/1000/workspace/", []string{"/vol1/1000/workspace"}, true},
		{"child card", "/vol1/1000", []string{"/vol1/1000/workspace"}, true},
		{"deep child", "/vol1", []string{"/vol1/1000/workspace"}, true},
		{"sibling prefix", "/vol1/1000", []string{"/vol1/1000x"}, false},
		{"parent card", "/vol1/1000/workspace", []string{"/vol1/1000"}, false},
		{"empty protected", "/vol1", []string{"", ""}, false},
		{"empty path", "", []string{"/vol1"}, false},
		{"root path", "/", []string{"/vol1/1000/workspace"}, true},
		{"nil protected", "/vol1", nil, false},
	}
	for _, c := range cases {
		if got := pathNeededByProtected(c.path, c.protected); got != c.want {
			t.Errorf("%s: pathNeededByProtected(%q, %v) = %v, want %v", c.name, c.path, c.protected, got, c.want)
		}
	}
}
