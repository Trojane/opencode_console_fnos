package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// --- 日志轮转 ---
//
// 活动文件始终保留在原路径，达到上限后 copytruncate：先把当前内容复制到临时
// 文件，再清空活动文件，最后把临时文件按 4 MiB 一片 gzip 成归档。这样日志页
// 读的路径一直存在，不会出现轮转瞬间 404；写入方也不会因为 rename 丢句柄。
//
// 归档只由本进程按 15 天 / 数量 / 总量清理。用户备份（opencode-data-*.tar.gz）
// 不在这里处理，也不自动删除。

type logRotatePolicy struct {
	MaxSize   int64
	ChunkSize int64
	MaxAge    time.Duration
	MaxFiles  int
	MaxTotal  int64
}

var (
	runtimeLog       *rotatingLog
	runtimeLogPolicy = logRotatePolicy{
		MaxSize:   10 << 20,
		ChunkSize: 4 << 20,
		MaxAge:    15 * 24 * time.Hour,
		MaxFiles:  20,
		MaxTotal:  100 << 20,
	}
	auditLogPolicy = logRotatePolicy{
		MaxSize:   10 << 20,
		ChunkSize: 4 << 20,
		MaxAge:    15 * 24 * time.Hour,
		MaxFiles:  50,
		MaxTotal:  100 << 20,
	}
)

type rotatingLog struct {
	mu        sync.Mutex
	cleanupMu sync.Mutex
	path      string
	prefix    string
	policy    logRotatePolicy
	f         *os.File
	size      int64
}

func newRotatingLog(path, prefix string, policy logRotatePolicy) (*rotatingLog, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("empty log path")
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	r := &rotatingLog{
		path:   path,
		prefix: prefix,
		policy: policy,
		f:      f,
		size:   st.Size(),
	}
	r.Cleanup()
	return r, nil
}

func (r *rotatingLog) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return 0, os.ErrClosed
	}
	if r.size > 0 && r.size+int64(len(p)) > r.policy.MaxSize {
		if err := r.rotateLocked(); err != nil {
			// 轮转失败不影响本次写入，但把错误留给 stderr（console.log），
			// 避免通过 logError 又写回同一个活动文件造成递归。
			fmt.Fprintf(os.Stderr, "[logrotate] rotate %s: %v\n", r.path, err)
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotateLocked 复制并清空活动文件，再同步压缩。轮转很少发生（10 MiB 一次），
// 同步压缩换来的是实现简单、不会有两个压缩任务同时写同一批归档。
func (r *rotatingLog) rotateLocked() error {
	if _, err := r.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.path), r.prefix+"-rotate-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, r.f); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := r.f.Truncate(0); err != nil {
		os.Remove(tmpName)
		return err
	}
	if _, err := r.f.Seek(0, io.SeekStart); err != nil {
		os.Remove(tmpName)
		return err
	}
	r.size = 0
	r.compressLocked(tmpName)
	return nil
}

func (r *rotatingLog) compressLocked(tmpName string) {
	defer os.Remove(tmpName)
	in, err := os.Open(tmpName)
	if err != nil {
		return
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil || st.Size() == 0 {
		return
	}
	ts := time.Now().Format("20060102-150405")
	part := 0
	remaining := st.Size()
	for remaining > 0 {
		part++
		name := r.archiveName(ts, part)
		out, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		gz := gzip.NewWriter(out)
		n := r.policy.ChunkSize
		if remaining < n {
			n = remaining
		}
		_, copyErr := io.CopyN(gz, in, n)
		closeErr := gz.Close()
		fileErr := out.Close()
		if copyErr != nil || closeErr != nil || fileErr != nil {
			os.Remove(name)
			return
		}
		remaining -= n
	}
	r.Cleanup()
}

func (r *rotatingLog) archiveName(ts string, part int) string {
	dir := filepath.Dir(r.path)
	for i := 0; ; i++ {
		name := fmt.Sprintf("%s-%s-%02d.log.gz", r.prefix, ts, part)
		if i > 0 {
			name = fmt.Sprintf("%s-%s-%02d-%d.log.gz", r.prefix, ts, part, i)
		}
		full := filepath.Join(dir, name)
		if _, err := os.Stat(full); os.IsNotExist(err) {
			return full
		}
	}
}

// Cleanup 按 15 天 / 数量 / 总量清理归档，最旧的先删。
func (r *rotatingLog) Cleanup() {
	r.cleanupMu.Lock()
	defer r.cleanupMu.Unlock()

	pattern := filepath.Join(filepath.Dir(r.path), r.prefix+"-*.log.gz")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}
	type archive struct {
		path string
		size int64
		mod  time.Time
	}
	files := make([]archive, 0, len(matches))
	for _, p := range matches {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		files = append(files, archive{path: p, size: st.Size(), mod: st.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod.Equal(files[j].mod) {
			return files[i].path < files[j].path
		}
		return files[i].mod.Before(files[j].mod)
	})

	cutoff := time.Now().Add(-r.policy.MaxAge)
	kept := files[:0]
	for _, f := range files {
		if f.mod.Before(cutoff) {
			os.Remove(f.path)
			continue
		}
		kept = append(kept, f)
	}
	files = kept

	if r.policy.MaxFiles > 0 && len(files) > r.policy.MaxFiles {
		drop := len(files) - r.policy.MaxFiles
		for i := 0; i < drop; i++ {
			os.Remove(files[i].path)
		}
		files = files[drop:]
	}
	if r.policy.MaxTotal > 0 {
		var total int64
		for _, f := range files {
			total += f.size
		}
		for len(files) > 0 && total > r.policy.MaxTotal {
			os.Remove(files[0].path)
			total -= files[0].size
			files = files[1:]
		}
	}
}

func (r *rotatingLog) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// logArchivePrefix 返回活动日志对应的归档前缀（opencode.log → opencode）。
func logArchivePrefix(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}
