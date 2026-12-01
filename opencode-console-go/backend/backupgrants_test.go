package main

import (
	"reflect"
	"testing"
)

// TestPlanBackupGrants 覆盖「改备份目录时该保留 / 该撤销哪些授权」的判定。
//
// 背景（1.0.23）：飞牛的选择器在选中目录时会把该目录授权给本应用，改一次备份目录
// 就在授权列表里多一张卡。这里只处理「仅为备份而授权」的目录，用户自己添加的工作
// 目录不能被撤销，当前备份目录与工作目录必须保留。
func TestPlanBackupGrants(t *testing.T) {
	const (
		a = "/vol1/1000/workspace"
		b = "/vol1/1000/backup"
		w = "/vol1/1000/project"
	)
	cases := []struct {
		name      string
		granted   []string
		base      string
		workspace string
		wantNext  []string
		wantRev   []string
	}{
		{
			name:     "first pick records base",
			granted:  nil,
			base:     a,
			wantNext: []string{a},
		},
		{
			name:     "changing base revokes the old one",
			granted:  []string{a},
			base:     b,
			wantNext: []string{b},
			wantRev:  []string{a},
		},
		{
			name:     "same base keeps itself",
			granted:  []string{a},
			base:     a,
			wantNext: []string{a},
		},
		{
			name:      "workspace is never revoked",
			granted:   []string{w},
			base:      b,
			workspace: w,
			wantNext:  []string{w, b},
		},
		{
			name:     "trailing slash is the same directory",
			granted:  []string{a + "/"},
			base:     a,
			wantNext: []string{a + "/"},
		},
		{
			name:     "back to default drops the grant",
			granted:  []string{a},
			base:     "",
			wantNext: nil,
			wantRev:  []string{a},
		},
		{
			name:      "empty entries are ignored",
			granted:   []string{"", a},
			base:      b,
			workspace: "",
			wantNext:  []string{b},
			wantRev:   []string{a},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			next, revoke := planBackupGrants(c.granted, c.base, c.workspace)
			if !reflect.DeepEqual(next, c.wantNext) {
				t.Errorf("next = %v, want %v", next, c.wantNext)
			}
			if !reflect.DeepEqual(revoke, c.wantRev) {
				t.Errorf("revoke = %v, want %v", revoke, c.wantRev)
			}
		})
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

// TestContainsDir 覆盖「升级补记」用的判定：旧配置里没记录过原备份目录，
// pruneBackupGrants 要先靠它判断该不该补记。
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
