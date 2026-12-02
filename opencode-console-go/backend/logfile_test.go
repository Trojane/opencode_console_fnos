package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readLogFile：不存在 / 普通文件 / 超限只取末尾，且末尾从完整的一行开始。
// 日志页的 SSE 首帧与 GET /api/logs 共用这个函数；「日志文件不可用」正是首帧
// 发不出来（文件不存在时 content 为空，被「变了才发」的规则吞掉）导致的。
func TestReadLogFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing", func(t *testing.T) {
		content, exists, err := readLogFile(filepath.Join(dir, "none.log"))
		if err != nil || exists || content != "" {
			t.Fatalf("missing file: content=%q exists=%v err=%v", content, exists, err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		p := filepath.Join(dir, "empty.log")
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		content, exists, err := readLogFile(p)
		if err != nil || !exists || content != "" {
			t.Fatalf("empty file: content=%q exists=%v err=%v", content, exists, err)
		}
	})

	t.Run("small", func(t *testing.T) {
		p := filepath.Join(dir, "small.log")
		if err := os.WriteFile(p, []byte("a\nb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		content, exists, err := readLogFile(p)
		if err != nil || !exists || content != "a\nb\n" {
			t.Fatalf("small: content=%q exists=%v err=%v", content, exists, err)
		}
	})

	t.Run("tail starts at a line boundary", func(t *testing.T) {
		p := filepath.Join(dir, "big.log")
		// 每行固定长度，方便断言「从哪一行开始」。
		line := strings.Repeat("x", 511) + "\n"
		n := (maxLogBytes / len(line)) + 20
		if err := os.WriteFile(p, []byte(strings.Repeat(line, n)), 0o644); err != nil {
			t.Fatal(err)
		}
		content, exists, err := readLogFile(p)
		if err != nil || !exists {
			t.Fatalf("big: exists=%v err=%v", exists, err)
		}
		head := "…（日志过长，仅显示末尾）\n"
		if !strings.HasPrefix(content, head) {
			t.Fatalf("big: missing tail hint, prefix=%q", content[:min(40, len(content))])
		}
		body := content[len(head):]
		if len(body) > maxLogBytes {
			t.Fatalf("big: tail %d bytes exceeds cap %d", len(body), maxLogBytes)
		}
		// 末尾那一段必须从完整的一行开始（512 个 x 后跟换行），不能以半个 x 开头。
		if len(body)%len(line) != 0 || strings.TrimRight(body, "x\n") != "" {
			t.Fatalf("big: tail does not start at a line boundary: len=%d", len(body))
		}
	})
}
