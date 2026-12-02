package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMigrateLegacyBackupDir 默认备份目录改名（backup → opencode备份）的启动迁移：
// 只搬本控制台的备份产物，用户自己的文件原地不动，旧目录清空后才删。
func TestMigrateLegacyBackupDir(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		// 迁移后旧目录是否应被删除（只有备份产物 → 删；还有用户文件 → 留）
		wantLegacyGone bool
	}{
		{
			// 备份产物必须带 14 位时间戳（见 isBackupFile / backupTimestampRe）才会被搬走；
			// 早期这里写成 `opencode-data-2.3.0-20261129`（只有 8 位日期），不是合法产物名，
			// 用例必然失败 —— 见 1.0.17 修复记录。
			name:           "only backup artifacts",
			files:          []string{"opencode-data-2.3.0-20261129010203.tar.gz", "opencode-data-x.part"},
			wantLegacyGone: true,
		},
		{
			name:           "with user files",
			files:          []string{"opencode-data-2.3.0-20261129010203.tar.gz", "notes.txt"},
			wantLegacyGone: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("OPENCODE_DATA_DIR", dir)
			legacy := filepath.Join(dir, legacyBackupDirName)
			if err := os.MkdirAll(filepath.Join(legacy, "pending"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				if err := os.WriteFile(filepath.Join(legacy, f), []byte("data"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// 旧版自我更新的待安装包目录，应随迁移被清掉
			if err := os.WriteFile(filepath.Join(legacy, "pending", "old.fpk"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}

			m := &UpdateManager{}
			m.migrateLegacyBackupDir()

			target := filepath.Join(dir, defaultBackupDirName)
			for _, f := range tc.files {
				_, srcErr := os.Stat(filepath.Join(legacy, f))
				_, dstErr := os.Stat(filepath.Join(target, f))
				if isBackupArtifact(f) {
					if !os.IsNotExist(srcErr) || dstErr != nil {
						t.Errorf("%s should have moved to %s (src err=%v, dst err=%v)", f, target, srcErr, dstErr)
					}
					continue
				}
				if srcErr != nil {
					t.Errorf("user file %s must stay in %s: %v", f, legacy, srcErr)
				}
			}
			if _, err := os.Stat(filepath.Join(legacy, "pending")); !os.IsNotExist(err) {
				t.Errorf("legacy pending dir should be removed (err=%v)", err)
			}
			_, err := os.Stat(legacy)
			gone := os.IsNotExist(err)
			if gone != tc.wantLegacyGone {
				t.Errorf("legacy dir removed = %v, want %v (err=%v)", gone, tc.wantLegacyGone, err)
			}
		})
	}
}

// TestMigrateLegacyBackupDirSkipped 用户设了自定义备份目录时不碰旧默认目录。
func TestMigrateLegacyBackupDirSkipped(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPENCODE_DATA_DIR", dir)
	legacy := filepath.Join(dir, legacyBackupDirName)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgLock.Lock()
	saved := cfg
	cfg.BackupDir = filepath.Join(dir, "custom")
	cfgLock.Unlock()
	defer func() {
		cfgLock.Lock()
		cfg = saved
		cfgLock.Unlock()
	}()

	m := &UpdateManager{renv: &RuntimeEnv{DataDir: dir, ConfigFile: filepath.Join(dir, "config.json")}}
	m.migrateLegacyBackupDir()

	if _, err := os.Stat(filepath.Join(legacy, "x")); !os.IsNotExist(err) {
		t.Fatal("unexpected file")
	}
	if _, err := os.Stat(filepath.Join(dir, defaultBackupDirName)); !os.IsNotExist(err) {
		t.Errorf("default dir must not be created when a custom backup dir is set")
	}
}

// TestNormalizeBackupDir 用户选的目录一律再并一层 opencode备份：备份包不与用户目录里的
// 其它文件混在一起；选中的目录本身已叫 opencode备份 时不再套娃。
func TestNormalizeBackupDir(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/vol1/1000/workspace", "/vol1/1000/workspace/opencode备份"},
		{"/vol1/1000/workspace/", "/vol1/1000/workspace/opencode备份"},
		{"/vol1/1000/workspace/opencode备份", "/vol1/1000/workspace/opencode备份"},
		{"/vol2", "/vol2/opencode备份"},
	}
	for _, c := range cases {
		if got := normalizeBackupDir(c.in); got != c.want {
			t.Errorf("normalizeBackupDir(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestMigrateCustomBackupDirIntoSubdir 旧版把用户选的目录直接当落点：升级后启动时把根下
// 的备份产物搬进 <所选目录>/opencode备份，用户自己的文件原地不动。
func TestMigrateCustomBackupDirIntoSubdir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPENCODE_DATA_DIR", dir)
	base := filepath.Join(dir, "custom")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	artifact := "opencode-data-2.3.0-20261129010203.tar.gz"
	if err := os.WriteFile(filepath.Join(base, artifact), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgLock.Lock()
	saved := cfg
	cfg.BackupDir = base
	cfgLock.Unlock()
	defer func() {
		cfgLock.Lock()
		cfg = saved
		cfgLock.Unlock()
	}()

	m := &UpdateManager{renv: &RuntimeEnv{DataDir: dir, ConfigFile: filepath.Join(dir, "config.json")}}
	m.migrateLegacyBackupDir()

	target := filepath.Join(base, defaultBackupDirName)
	if _, err := os.Stat(filepath.Join(target, artifact)); err != nil {
		t.Errorf("backup artifact not migrated into %s: %v", target, err)
	}
	if _, err := os.Stat(filepath.Join(base, "notes.txt")); err != nil {
		t.Errorf("user file must stay where it was: %v", err)
	}
	// 1.0.29：配置直接存实际落点，下一次启动不再把 target 当父目录继续套娃。
	if got := GetConfig().BackupDir; got != target {
		t.Errorf("BackupDir = %q, want actual %q", got, target)
	}
}
