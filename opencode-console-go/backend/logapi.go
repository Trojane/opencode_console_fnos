package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func normalizeLogSource(source string) string {
	if source == "ops" {
		return "ops"
	}
	return "runtime"
}

func (m *AdminMux) logPath(source string) string {
	if normalizeLogSource(source) == "ops" {
		return m.renv.OpsLogFile
	}
	return m.renv.LogFile
}

func (m *AdminMux) handleLogArchives(w http.ResponseWriter, r *http.Request) {
	source := normalizeLogSource(r.URL.Query().Get("source"))
	archives, err := listLogArchives(m.logPath(source))
	if err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_log_read_failed", "读取日志归档失败: %s", "detail", err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "source": source, "archives": archives})
}

func (m *AdminMux) handleLogArchive(w http.ResponseWriter, r *http.Request) {
	source := normalizeLogSource(r.URL.Query().Get("source"))
	name := r.URL.Query().Get("name")
	full, ok := resolveLogArchive(m.logPath(source), name)
	if !ok {
		writeErrU(w, http.StatusNotFound, "err_log_missing", "日志归档不存在")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErrU(w, http.StatusNotFound, "err_log_missing", "日志归档不存在")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_log_read_failed", "读取日志归档失败: %s", "detail", err.Error())
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(full)+`"`)
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
}

type logArchiveInfo struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

func listLogArchives(path string) ([]logArchiveInfo, error) {
	if strings.TrimSpace(path) == "" {
		return []logArchiveInfo{}, nil
	}
	prefix := logArchivePrefix(path)
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), prefix+"-*.log.gz"))
	if err != nil {
		return nil, err
	}
	out := make([]logArchiveInfo, 0, len(matches))
	for _, p := range matches {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		out = append(out, logArchiveInfo{
			Name:    filepath.Base(p),
			Size:    st.Size(),
			ModTime: st.ModTime().Format(time.RFC3339),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

func resolveLogArchive(path, name string) (string, bool) {
	if strings.TrimSpace(path) == "" || name == "" {
		return "", false
	}
	base := filepath.Base(name)
	if base != name {
		return "", false
	}
	prefix := logArchivePrefix(path)
	if !strings.HasPrefix(base, prefix+"-") || !strings.HasSuffix(base, ".log.gz") {
		return "", false
	}
	full := filepath.Join(filepath.Dir(path), base)
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		return "", false
	}
	return full, true
}

func logArchiveLabel(path, name string) string {
	return fmt.Sprintf("%s/%s", filepath.Base(filepath.Dir(path)), name)
}
