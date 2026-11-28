package main

// 控制台插件（console plugin）：装进控制台自己的小扩展包，用来「按需点亮功能」。
//
// 与 opencode 的插件（`opencode plugin …` / profile 里那些 npm 包）不是一回事：
// 这里管的是**控制台界面**的能力开关。一个插件就是一个目录，里面放 plugin.json：
//
//	{
//	  "id": "opencode-fnos-advanced",
//	  "name": "增强插件（目录桥）",
//	  "version": "1.0.0",
//	  "description": "给控制台补上「目录」页签：授权、打开、设为工作目录",
//	  "features": ["directories"]
//	}
//
// 安装位置：<DataDir>/console-plugins/<id>/；内置包在 <APPDIR>/console-plugins/<id>/，
// 所以离线也能装（插件页「从 NAS 安装」直接选内置包或上传 zip）。
// 前端只认 features：没有 features 里的 "providers"，OpenCode 设置页就不出现「模型供应商」。
//
// 注意：`opencode-fnos-advanced`（目录增强）自 2.3.14 起**已并入控制台本体**——目录页签、
// 授权共享目录、备份/恢复、添加目录、设为工作目录都是控制台自带能力，恒常显示。
// 它的 console 插件包只保留在旧版本的数据目录里，扫描时按 integratedConsolePluginIDs 忽略，
// 免得升级上来的用户还看到一条「装/卸插件控制目录页签」的入口。

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// consolePluginManifest 是 plugin.json 的结构。
type consolePluginManifest struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description,omitempty"`
	Author      string   `json:"author,omitempty"`
	Features    []string `json:"features,omitempty"`
	// Restart 表示装完要不要重启才能生效：
	//   ""/"none"  立即生效（features 只影响前端页签）
	//   "opencode" 需要重启 opencode 服务
	//   "app"      需要重启控制台应用本身
	// 前端据此决定「直接生效」还是弹窗提醒。
	Restart string `json:"restart,omitempty"`
}

// consolePlugin 是对外快照（列表页用）。Builtin 表示内置包里有、Installed 表示已装。
type consolePlugin struct {
	consolePluginManifest
	Builtin   bool `json:"builtin"`
	Installed bool `json:"installed"`
}

// consolePluginIDRe 限定插件 id：它会直接当目录名用，不能带路径分隔符或 ..
var consolePluginIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)

// integratedConsolePluginIDs 是「功能已经并入控制台本体」的旧插件 id。
// 它们的 plugin.json 可能还留在 <DataDir>/console-plugins/ 里（升级上来的设备），
// 但列插件、汇总 features 时一律忽略：对应页面现在恒常可用，不再由插件控制。
var integratedConsolePluginIDs = map[string]bool{
	"opencode-fnos-advanced": true, // 目录页签（授权/备份/添加目录/设为工作目录）
}

func (m *AdminMux) consolePluginsDir() string {
	if m.renv.DataDir == "" {
		return ""
	}
	return filepath.Join(m.renv.DataDir, "console-plugins")
}

func (m *AdminMux) builtinConsolePluginsDir() string {
	if m.renv.TRIMAppDest == "" {
		return ""
	}
	return filepath.Join(m.renv.TRIMAppDest, "console-plugins")
}

// readConsolePlugin 读一个插件目录里的 plugin.json（读不到返回 nil）。
func readConsolePlugin(dir string) *consolePluginManifest {
	data, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
	if err != nil {
		return nil
	}
	var mf consolePluginManifest
	if err := json.Unmarshal(data, &mf); err != nil {
		return nil
	}
	if mf.ID == "" || !consolePluginIDRe.MatchString(mf.ID) {
		return nil
	}
	if mf.Name == "" {
		mf.Name = mf.ID
	}
	return &mf
}

// scanConsolePlugins 扫一个目录下的插件（每个子目录一个插件）。
func scanConsolePlugins(dir string) map[string]consolePluginManifest {
	out := map[string]consolePluginManifest{}
	if dir == "" {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if mf := readConsolePlugin(filepath.Join(dir, e.Name())); mf != nil {
			if integratedConsolePluginIDs[mf.ID] {
				continue
			}
			out[mf.ID] = *mf
		}
	}
	return out
}

// handleConsolePlugins 返回内置 / 已安装插件列表，以及当前生效的 features。
func (m *AdminMux) handleConsolePlugins(w http.ResponseWriter, r *http.Request) {
	installedDir := m.consolePluginsDir()
	builtinDir := m.builtinConsolePluginsDir()
	builtin := scanConsolePlugins(builtinDir)
	installed := scanConsolePlugins(installedDir)

	list := make([]consolePlugin, 0, len(builtin)+len(installed))
	seen := map[string]bool{}
	for id, mf := range builtin {
		list = append(list, consolePlugin{
			consolePluginManifest: mf,
			Builtin:               true,
			Installed:             installed[id].ID != "",
		})
		seen[id] = true
	}
	for id, mf := range installed {
		if seen[id] {
			continue
		}
		list = append(list, consolePlugin{consolePluginManifest: mf, Installed: true})
	}
	features := map[string]bool{}
	for _, mf := range installed {
		for _, f := range mf.Features {
			features[f] = true
		}
	}
	writeJSON(w, map[string]interface{}{
		"ok":         true,
		"plugins":    list,
		"features":   features,
		"installDir": installedDir,
		"builtinDir": builtinDir,
	})
}

// handleConsolePluginInstall 安装内置插件（{id}）。
func (m *AdminMux) handleConsolePluginInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "无法解析请求体")
		return
	}
	if !consolePluginIDRe.MatchString(req.ID) {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "插件 id 不合法")
		return
	}
	src := filepath.Join(m.builtinConsolePluginsDir(), req.ID)
	if readConsolePlugin(src) == nil {
		writeErrU(w, http.StatusNotFound, "err_bad_request", "找不到该内置插件", "detail", req.ID)
		return
	}
	if err := m.installConsolePluginDir(src, req.ID); err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_bad_request", "安装失败: %s", "detail", err.Error())
		return
	}
	restart := "none"
	if mf := readConsolePlugin(filepath.Join(m.consolePluginsDir(), req.ID)); mf != nil {
		restart = normalizeRestart(mf.Restart)
	}
	writeJSON(w, map[string]interface{}{"ok": true, "id": req.ID, "restart": restart})
}

// normalizeRestart 把 plugin.json 里的 restart 收敛成三个值之一。
func normalizeRestart(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "app":
		return "app"
	case "opencode", "service":
		return "opencode"
	default:
		return "none"
	}
}

// handleConsolePluginUpload 从浏览器上传的 zip 安装。
func (m *AdminMux) handleConsolePluginUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "上传内容无法解析: %s", "detail", err.Error())
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "缺少文件字段 file")
		return
	}
	defer file.Close()
	if !strings.HasSuffix(strings.ToLower(hdr.Filename), ".zip") {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "只支持 .zip 插件包")
		return
	}
	tmp, err := os.CreateTemp("", "console-plugin-*.zip")
	if err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_bad_request", "临时文件创建失败")
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, io.LimitReader(file, 64<<20)); err != nil {
		tmp.Close()
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "保存上传文件失败")
		return
	}
	tmp.Close()
	id, err := m.installConsolePluginZip(tmpPath)
	if err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "安装失败: %s", "detail", err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "id": id, "restart": m.installedRestart(id)})
}

// handleConsolePluginInstallPath 从 NAS 上的路径安装：可以是 zip，也可以是解压好的目录。
func (m *AdminMux) handleConsolePluginInstallPath(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "无法解析请求体")
		return
	}
	p := strings.TrimSpace(req.Path)
	if p == "" || !filepath.IsAbs(p) {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "请填写 NAS 上的绝对路径")
		return
	}
	st, err := os.Stat(p)
	if err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "路径不存在: %s", "detail", err.Error())
		return
	}
	if st.IsDir() {
		mf := readConsolePlugin(p)
		if mf == nil {
			writeErrU(w, http.StatusBadRequest, "err_bad_request", "该目录里没有合法的 plugin.json")
			return
		}
		if err := m.installConsolePluginDir(p, mf.ID); err != nil {
			writeErrU(w, http.StatusInternalServerError, "err_bad_request", "安装失败: %s", "detail", err.Error())
			return
		}
		writeJSON(w, map[string]interface{}{"ok": true, "id": mf.ID, "restart": normalizeRestart(mf.Restart)})
		return
	}
	id, err := m.installConsolePluginZip(p)
	if err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "安装失败: %s", "detail", err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "id": id, "restart": m.installedRestart(id)})
}

// handleConsolePluginUninstall 卸载（删掉安装目录，内置包不受影响）。
func (m *AdminMux) handleConsolePluginUninstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "无法解析请求体")
		return
	}
	if !consolePluginIDRe.MatchString(req.ID) {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "插件 id 不合法")
		return
	}
	dir := filepath.Join(m.consolePluginsDir(), req.ID)
	if !strings.HasPrefix(filepath.Clean(dir), filepath.Clean(m.consolePluginsDir())+string(os.PathSeparator)) {
		writeErrU(w, http.StatusBadRequest, "err_bad_request", "插件 id 不合法")
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		writeErrU(w, http.StatusInternalServerError, "err_bad_request", "卸载失败: %s", "detail", err.Error())
		return
	}
	logInfo("[console-plugin] uninstalled %s", req.ID)
	writeJSON(w, map[string]interface{}{"ok": true})
}

// installedRestart 读已安装插件的 restart 要求。
func (m *AdminMux) installedRestart(id string) string {
	if mf := readConsolePlugin(filepath.Join(m.consolePluginsDir(), id)); mf != nil {
		return normalizeRestart(mf.Restart)
	}
	return "none"
}

// installConsolePluginDir 把 src 目录整体复制到 <plugins>/<id>（先写临时目录再替换）。
func (m *AdminMux) installConsolePluginDir(src, id string) error {
	root := m.consolePluginsDir()
	if root == "" {
		return fmt.Errorf("data dir unavailable")
	}
	if !consolePluginIDRe.MatchString(id) {
		return fmt.Errorf("invalid plugin id")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".installing-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := copyDirInto(src, filepath.Join(tmp, "pkg")); err != nil {
		return err
	}
	return replaceDir(filepath.Join(tmp, "pkg"), filepath.Join(root, id))
}

// installConsolePluginZip 解压 zip 到插件目录，返回插件 id。
func (m *AdminMux) installConsolePluginZip(zipPath string) (string, error) {
	root := m.consolePluginsDir()
	if root == "" {
		return "", fmt.Errorf("data dir unavailable")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, ".installing-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	unpacked := filepath.Join(tmp, "pkg")
	if err := extractZipTo(zipPath, unpacked); err != nil {
		return "", err
	}
	// 允许 zip 里只有一层顶层目录（常见的打包方式）
	if readConsolePlugin(unpacked) == nil {
		entries, _ := os.ReadDir(unpacked)
		if len(entries) == 1 && entries[0].IsDir() {
			inner := filepath.Join(unpacked, entries[0].Name())
			if readConsolePlugin(inner) != nil {
				unpacked = inner
			}
		}
	}
	mf := readConsolePlugin(unpacked)
	if mf == nil {
		return "", fmt.Errorf("压缩包里没有合法的 plugin.json")
	}
	if err := replaceDir(unpacked, filepath.Join(root, mf.ID)); err != nil {
		return "", err
	}
	logInfo("[console-plugin] installed %s %s", mf.ID, mf.Version)
	return mf.ID, nil
}

// replaceDir 用 src 替换 dst（先删旧的，再把新的 rename 过去）。
func replaceDir(src, dst string) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

// copyDirInto 递归复制目录（符号链接跳过，避免把宿主路径带进插件目录）。
func copyDirInto(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

// extractZipTo 解压 zip，逐条检查路径（拒绝 ../ 与绝对路径），并限制条目数与解压总量。
func extractZipTo(zipPath, dst string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("不是有效的 zip: %w", err)
	}
	defer zr.Close()
	if len(zr.File) > 2000 {
		return fmt.Errorf("压缩包条目过多")
	}
	var total int64
	base := filepath.Clean(dst)
	for _, f := range zr.File {
		name := filepath.Clean(f.Name)
		if name == "." {
			continue
		}
		if filepath.IsAbs(name) || strings.HasPrefix(name, "..") {
			return fmt.Errorf("压缩包里有非法路径: %s", f.Name)
		}
		target := filepath.Join(base, name)
		if !strings.HasPrefix(target, base+string(os.PathSeparator)) {
			return fmt.Errorf("压缩包里有非法路径: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		total += int64(f.UncompressedSize64)
		if total > 64<<20 {
			return fmt.Errorf("解压后体积超过 64MB")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, io.LimitReader(rc, 32<<20))
		out.Close()
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// --- 共享目录里的插件包 ---

// pluginPackageDirs 返回可以放插件包的目录：数据共享目录（TRIM_DATA_SHARE_PATHS）。
//
// 为什么需要：扩展宿主（飞牛桌面 iframe）里没有原生文件选择器，SDK 的 pickUserFile
// 是未实现占位、openAppAuth 只能打开网页授权页。与其每次弹一个浏览器窗口，不如让
// 用户把 plugin.zip 放进共享目录（文件管理器里就能上传），控制台直接列出来点选。
func (m *AdminMux) pluginPackageDirs() []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			seen[p] = true
			out = append(out, p)
		}
	}
	if v := os.Getenv("TRIM_DATA_SHARE_PATHS"); v != "" {
		for _, p := range strings.Split(v, ":") {
			add(p)
		}
	}
	if len(out) == 0 {
		if matches, _ := filepath.Glob("/vol*/@appshare/opencode-console"); len(matches) > 0 {
			for _, p := range matches {
				add(p)
			}
		}
	}
	// 兜底：用户没授权共享目录时，至少有个固定的投放位置
	add(filepath.Join(dataDirFromEnv(), "plugin-packages"))
	return out
}

// handleConsolePluginPackages 列出共享目录下可安装的插件包：
//   - 以 .zip 结尾的文件；
//   - 含合法 plugin.json 的子目录（已解压的插件）。
func (m *AdminMux) handleConsolePluginPackages(w http.ResponseWriter, r *http.Request) {
	dirs := m.pluginPackageDirs()
	type pkgEntry struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Kind string `json:"kind"` // zip | dir
	}
	list := make([]pkgEntry, 0)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if e.IsDir() {
				if readConsolePlugin(p) != nil {
					list = append(list, pkgEntry{Name: e.Name(), Path: p, Kind: "dir"})
				}
				continue
			}
			if strings.HasSuffix(strings.ToLower(e.Name()), ".zip") {
				list = append(list, pkgEntry{Name: e.Name(), Path: p, Kind: "zip"})
			}
		}
	}
	writeJSON(w, map[string]interface{}{"dirs": dirs, "packages": list})
}
