package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLegacyOpencodePortMigration 锁定旧默认端口的迁移行为：
//   - 2.1.x 写下的 13080、2.2.0~2.2.2 安装向导写下的 4096，都按历史默认值迁到 14567；
//   - 用户自己改过的端口（5000）不能动；
//   - 已经带当前 configVersion 的配置即使端口是 4096 也尊重用户选择。
func TestLegacyOpencodePortMigration(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"legacy 13080", `{"opencodePort":13080,"authEnabled":true}`, 14567},
		{"legacy wizard 4096", `{"opencodePort":4096,"authEnabled":true}`, 14567},
		{"v1 wizard 4096", `{"configVersion":1,"opencodePort":4096,"authEnabled":true}`, 14567},
		{"user custom 5000", `{"opencodePort":5000,"authEnabled":true}`, 5000},
		{"already migrated 4096", `{"configVersion":2,"opencodePort":4096,"authEnabled":true}`, 4096},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			def := defaultConfig()
			got := loadJSONFile(path, &def)
			if got.OpencodePort != c.want {
				t.Fatalf("opencodePort = %d, want %d", got.OpencodePort, c.want)
			}
		})
	}
}

// TestLanDirectRemovedOnMigration 锁定 2.2.5 的语义变化：
// 「局域网直连」开关已移除，旧配置里的 lanDirect=true 必须在迁移时清掉
// （绑定地址现在只看 remoteTunnel）。
func TestLanDirectRemovedOnMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"configVersion":1,"opencodePort":14567,"lanDirect":true,"authEnabled":true}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	def := defaultConfig()
	got := loadJSONFile(path, &def)
	if got.LanDirect {
		t.Fatal("lanDirect should be cleared on migration")
	}
	if got.ConfigVersion != currentConfigVersion {
		t.Fatalf("configVersion = %d, want %d", got.ConfigVersion, currentConfigVersion)
	}
}
