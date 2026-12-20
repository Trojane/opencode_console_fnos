package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 配置由别的应用用户创建、权限只给它自己时，读取错误必须带路径与权限提示，
// 这样前端显示可读的引导，而不是一条裸的 permission denied。
func TestProviderConfigAccessErrorMapped(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受文件权限限制")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	cfgDir := filepath.Join(dir, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(cfgDir, "opencode.json")
	if err := os.WriteFile(cfg, []byte(`{"providers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o600) })

	_, err := loadProviderConfig(cfg, "")
	var pe *providerConfigAccessError
	if !errors.As(err, &pe) {
		t.Fatalf("loadProviderConfig err = %v, want providerConfigAccessError", err)
	}
	if pe.Path != cfg || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("access error = %+v, want path=%s and ErrPermission", pe, cfg)
	}

	rec := httptest.NewRecorder()
	writeProviderConfigError(rec, err)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "err_provider_config_permission" {
		t.Fatalf("body code = %v: %s", body["code"], rec.Body.String())
	}
	params, _ := body["params"].(map[string]interface{})
	if params["path"] != cfg {
		t.Fatalf("body params = %v", params["path"])
	}
}

// 自己就是属主但文件只读时：启动检测只提示、不改写文件（原子替换会改变用户自己
// 设置的权限，可能造成意外放权）。
func TestEnsureProviderConfigWritableOwnReadOnlyNoChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受文件权限限制")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	cfgDir := filepath.Join(dir, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(cfgDir, "opencode.json")
	content := []byte(`{"providers":{}}`)
	if err := os.WriteFile(cfg, content, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o600) })

	ensureProviderConfigWritable(dir)
	got, err := os.ReadFile(cfg)
	if err != nil {
		// 0400 自己仍可读
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("content changed: %s", got)
	}
	st, err := os.Stat(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o400 {
		t.Fatalf("mode changed to %o, want 400", st.Mode().Perm())
	}
}

// fnOS 路径转换失败（例如网关 code=200006）时不能再返回 500：界面辅助功能降级为
// 空结果，且 200 响应不触发前端错误提示。
func TestConvertPathDegradesOnFailure(t *testing.T) {
	m := &AdminMux{fnos: &FnosClient{}} // Token 为空 → callCtx 直接报错，不连网关
	body := `{"paths":["/vol1/1000/Workspace"],"language":"zh-CN"}`
	rec := httptest.NewRecorder()
	m.handleConvertPath(rec, httptest.NewRequest(http.MethodPost, "/api/fnos/convert-path", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] != true || out["degraded"] != true {
		t.Fatalf("body = %s", rec.Body.String())
	}
	items, ok := out["result"].([]interface{})
	if !ok || len(items) != 0 {
		t.Fatalf("result = %#v, want empty array", out["result"])
	}

	// fnos 为 nil 同样降级，不能 panic。
	m2 := &AdminMux{}
	rec = httptest.NewRecorder()
	m2.handleConvertPath(rec, httptest.NewRequest(http.MethodPost, "/api/fnos/convert-path", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("nil fnos status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}
