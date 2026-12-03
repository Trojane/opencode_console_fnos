package main

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
)

const projectArchiveTestSetup = `
const { DatabaseSync } = require('node:sqlite');
const d = new DatabaseSync(process.argv[1]);
d.exec('CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT NOT NULL, time_archived INTEGER)');
d.exec('CREATE TABLE session_v2 (id TEXT PRIMARY KEY, project_id TEXT, directory TEXT, time_archived INTEGER)');
d.exec("INSERT INTO project VALUES ('a', '/work/a', NULL), ('b', '/work/b', 123)");
d.exec("INSERT INTO session_v2 VALUES ('s1', 'a', '/work/a/sub', NULL), ('s2', 'b', '/work/b', 123), ('s3', 'a', '/work/a', 777)");
d.close();
`

const projectArchiveTestQuery = `
const { DatabaseSync } = require('node:sqlite');
const d = new DatabaseSync(process.argv[1]);
console.log(JSON.stringify(d.prepare('SELECT worktree, time_archived FROM project ORDER BY worktree').all()));
d.close();
`

const projectArchiveSessionTestQuery = `
const { DatabaseSync } = require('node:sqlite');
const d = new DatabaseSync(process.argv[1]);
console.log(JSON.stringify(d.prepare('SELECT id, time_archived FROM session_v2 ORDER BY id').all()));
d.close();
`

func TestUpdateOpencodeProjectArchive(t *testing.T) {
	node := findNodeBinary()
	if node == "" {
		t.Skip("node not installed")
	}
	db := filepath.Join(t.TempDir(), "opencode.db")
	if out, err := exec.Command(node, "-e", projectArchiveTestSetup, db).CombinedOutput(); err != nil {
		t.Fatalf("create test db: %v (%s)", err, out)
	}

	if err := updateOpencodeProjectArchive(node, db, "/work/a", "/work/b"); err != nil {
		t.Fatalf("archive: %v", err)
	}
	assertProjectArchived(t, node, db, "/work/a", true)
	assertProjectArchived(t, node, db, "/work/b", false)
	assertSessionArchived(t, node, db, "s1", true)
	assertSessionArchived(t, node, db, "s2", false)
	assertSessionArchived(t, node, db, "s3", true)

	if err := updateOpencodeProjectArchive(node, db, "", "/work/a"); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	assertProjectArchived(t, node, db, "/work/a", false)
	assertSessionArchived(t, node, db, "s1", false)
	assertSessionArchived(t, node, db, "s3", false)

	// 数据库不存在时应该静默跳过，不把工作目录保存拖失败。
	if err := updateOpencodeProjectArchive(node, filepath.Join(t.TempDir(), "missing.db"), "/work/a", ""); err != nil {
		t.Fatalf("missing db: %v", err)
	}
}

func assertSessionArchived(t *testing.T, node, db, id string, want bool) {
	t.Helper()
	out, err := exec.Command(node, "-e", projectArchiveSessionTestQuery, db).CombinedOutput()
	if err != nil {
		t.Fatalf("query sessions: %v (%s)", err, out)
	}
	var rows []struct {
		ID           string `json:"id"`
		TimeArchived *int64 `json:"time_archived"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("parse sessions: %v (%s)", err, out)
	}
	for _, row := range rows {
		if row.ID != id {
			continue
		}
		got := row.TimeArchived != nil
		if got != want {
			t.Fatalf("session %s archived = %v, want %v", id, got, want)
		}
		return
	}
	t.Fatalf("session %s not found in %s", id, out)
}

func assertProjectArchived(t *testing.T, node, db, worktree string, want bool) {
	t.Helper()
	out, err := exec.Command(node, "-e", projectArchiveTestQuery, db).CombinedOutput()
	if err != nil {
		t.Fatalf("query projects: %v (%s)", err, out)
	}
	var rows []struct {
		Worktree     string `json:"worktree"`
		TimeArchived *int64 `json:"time_archived"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("parse projects: %v (%s)", err, out)
	}
	for _, row := range rows {
		if row.Worktree != worktree {
			continue
		}
		got := row.TimeArchived != nil
		if got != want {
			t.Fatalf("%s archived = %v, want %v", worktree, got, want)
		}
		return
	}
	t.Fatalf("project %s not found in %s", worktree, out)
}
