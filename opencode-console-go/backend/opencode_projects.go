package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// opencode 把每个作为 cwd 打开过的目录持久化成 project 行；切换工作目录时
// opencode 不会删掉旧 project，所以旧目录会一直留在它的项目列表里。
// opencode 没有删除/归档 project 的 HTTP API，只能改数据库里的 time_archived：
// 非空时 GET /api/project（以及 UI 的项目列表）默认不再返回它，会话数据仍然保留。
const (
	opencodeProjectArchiveTimeout = 5 * time.Second

	// node:sqlite 是 Node 22+ 内置模块，控制台已经依赖 nodejs_v24，不需要再引入
	// Go 侧 SQLite 驱动（CGO）。
	opencodeProjectArchiveScript = `
const { DatabaseSync } = require('node:sqlite');
const fs = require('node:fs');
const [dbPath, archive, unarchive] = process.argv.slice(1);
if (!dbPath || !fs.existsSync(dbPath)) process.exit(0);
const db = new DatabaseSync(dbPath);
db.exec('PRAGMA busy_timeout=4000');
const hasSessions = !!db.prepare(
  "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'session_v2'"
).get();
const now = Date.now();
let archived = 0;
let unarchived = 0;
let sessionsArchived = 0;
let sessionsUnarchived = 0;
if (archive) {
  archived = Number(db.prepare(
    'UPDATE project SET time_archived = ? WHERE worktree = ? AND time_archived IS NULL'
  ).run(now, archive).changes);
  if (hasSessions) {
    sessionsArchived = Number(db.prepare(
      'UPDATE session_v2 SET time_archived = ? WHERE time_archived IS NULL AND (project_id IN (SELECT id FROM project WHERE worktree = ?) OR directory = ?)'
    ).run(now, archive, archive).changes);
  }
}
if (unarchive) {
  unarchived = Number(db.prepare(
    'UPDATE project SET time_archived = NULL WHERE worktree = ?'
  ).run(unarchive).changes);
  if (hasSessions) {
    sessionsUnarchived = Number(db.prepare(
      'UPDATE session_v2 SET time_archived = NULL WHERE time_archived IS NOT NULL AND (project_id IN (SELECT id FROM project WHERE worktree = ?) OR directory = ?)'
    ).run(unarchive, unarchive).changes);
  }
}
db.close();
console.log(JSON.stringify({ archived, unarchived, sessionsArchived, sessionsUnarchived }));
`
)

// archiveOpencodeWorkspaceProjects 把旧工作目录对应的 opencode 项目归档，并恢复
// 新工作目录的项目。归档只是让项目从列表里消失，不删除项目/会话；切回该目录时
// 会重新取消归档。
//
// 失败只记 WARN：项目列表清理是锦上添花，不能因为 Node/SQLite 不可用就让
// 工作目录的保存失败。
func (m *OpencodeManager) archiveOpencodeWorkspaceProjects(archive, unarchive string) {
	if m == nil || m.renv == nil {
		return
	}
	m.projectMu.Lock()
	defer m.projectMu.Unlock()
	archive = cleanProjectPath(archive)
	unarchive = cleanProjectPath(unarchive)
	if archive != "" && samePath(archive, unarchive) {
		// 同一个目录只需要确保它是可见的。
		archive = ""
	}
	if archive == "" && unarchive == "" {
		return
	}
	home := m.effectiveHome()
	if home == "" {
		return
	}
	db := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if st, err := os.Stat(db); err != nil || st.IsDir() {
		return
	}
	node := findNodeBinary()
	if node == "" {
		logWarn("[opencode] project archive skipped: node not found")
		return
	}
	if err := updateOpencodeProjectArchive(node, db, archive, unarchive); err != nil {
		logWarn("[opencode] project archive failed: %v", err)
		return
	}
	logInfo("[opencode] project archive updated: archive=%q unarchive=%q", archive, unarchive)
}

func cleanProjectPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// updateOpencodeProjectArchive 用 Node 内置的 node:sqlite 执行更新。
// 参数通过 argv 传给脚本，不拼进 JS 源码，路径里出现引号/空格也不会出问题。
func updateOpencodeProjectArchive(node, db, archive, unarchive string) error {
	ctx, cancel := context.WithTimeout(context.Background(), opencodeProjectArchiveTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "-e", opencodeProjectArchiveScript, db, archive, unarchive)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("node timed out after %s", opencodeProjectArchiveTimeout)
		}
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// findNodeBinary 优先用 PATH；控制台进程的 PATH 不一定包含飞牛应用商店的
// nodejs 目录，所以补几个固定位置。找不到时返回空串，由调用方跳过。
func findNodeBinary() string {
	if p, err := exec.LookPath("node"); err == nil {
		return p
	}
	for _, p := range []string{
		"/var/apps/nodejs_v24/target/bin/node",
		"/usr/local/bin/node",
		"/usr/bin/node",
	} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}
