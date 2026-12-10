package main

// providers_runtime_test.go —— 「别处添加的供应商和模型」的读取与吸收。
//
// 控制台的供应商页一直只读写 opencode 配置文件里的 providers 块；而用户还用
// `opencode auth login`、环境变量、别的手写配置加过供应商与模型。本测试覆盖：
//   - 运行期有、配置文件没有的供应商 → 作为 runtime-only 补进列表；
//   - 运行期模型比配置多 → 补进对应供应商的模型目录（FromRuntime）；
//   - 配置文件里的 id 优先，不会被运行期条目覆盖；
//   - runtime-only / 内置条目不能改名、不能被删除；
//   - 保存 runtime-only 条目 = 吸收进配置文件（之后就能正常编辑）。
// 在 Linux 上跑：go test ./...

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeRuntimeProviders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	cfgPath := writeTemp(t, dir, "opencode.json", `{
	  "$schema": "https://opencode.ai/config.json",
	  "providers": {
	    "relay": {
	      "name": "中转站",
	      "package": "@opencode/ai/providers/openai-compatible",
	      "settings": {"baseURL": "https://relay.example/v1", "apiKey": "sk-verysecret-1234"},
	      "models": {"relay-model-a": {"name": "A", "limit": {"context": 128000}}}
	    }
	  }
	}`)
	store, err := loadProviderConfig(cfgPath, "")
	if err != nil {
		t.Fatal(err)
	}

	runtime := []providerRuntimeEntry{
		// 配置文件里已有：运行期多了一个模型 → 补进模型目录
		{ID: "relay", Name: "中转站", Source: "config"},
		// 认证登录 / 环境变量带来的：配置文件里没有 → 整条补进来
		{
			ID:      "anthropic",
			Name:    "Anthropic",
			Source:  "config",
			Package: "@opencode/ai/providers/anthropic-compatible",
			Env: struct {
				APIKey string `json:"apiKey"`
			}{APIKey: "sk-ant"},
			Settings: struct {
				APIKey  string `json:"apiKey"`
				BaseURL string `json:"baseURL"`
			}{BaseURL: "https://api.anthropic.com/v1"},
		},
		// 内置供应商
		{
			ID:      "openai",
			Name:    "OpenAI",
			Source:  "built-in",
			Package: "@opencode/ai/providers/openai",
		},
	}
	runtime[0].Models = []struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		Reasoning  bool   `json:"reasoning"`
		Attachment bool   `json:"attachment"`
		Cost       struct {
			Input      float64 `json:"input"`
			Output     float64 `json:"output"`
			CacheRead  float64 `json:"cache_read"`
			CacheWrite float64 `json:"cache_write"`
		} `json:"cost"`
	}{
		{ID: "relay-model-a", Name: "A"},
		{ID: "relay-model-b", Name: "B", Reasoning: true, Attachment: true},
	}

	mergeRuntimeProviders(store, runtime, nil)

	if len(store.entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(store.entries))
	}
	relay := store.find("relay")
	if relay == nil || relay.Source != "config" {
		t.Fatalf("relay = %+v", relay)
	}
	if len(relay.Models) != 2 {
		t.Fatalf("relay models = %d, want 2 (配置 1 + 运行期 1)", len(relay.Models))
	}
	if relay.Models[0].FromRuntime {
		t.Fatalf("配置里已有的模型不应标成运行期补全")
	}
	if !relay.Models[1].FromRuntime || relay.Models[1].Name != "B" || !relay.Models[1].Reasoning {
		t.Fatalf("运行期模型 = %+v", relay.Models[1])
	}
	if got := strings.Join(relay.Models[1].Inputs, ","); got != "text,image" {
		t.Fatalf("attachment 模型输入类型 = %s", got)
	}

	anth := store.find("anthropic")
	if anth == nil || anth.Source != "runtime-only" || anth.Builtin {
		t.Fatalf("anthropic = %+v", anth)
	}
	if anth.BaseURL != "https://api.anthropic.com/v1" || !anth.APIKeySet {
		t.Fatalf("anthropic 应有的地址/密钥标记缺失: %+v", anth)
	}
	if anth.Protocol != "anthropic" {
		t.Fatalf("anthropic 协议 = %s", anth.Protocol)
	}

	builtin := store.find("openai")
	if builtin == nil || !builtin.Builtin {
		t.Fatalf("openai 应标记为内置: %+v", builtin)
	}

	// 配置文件里的 id 不被运行期条目覆盖
	if _, ok := store.fileIDs["anthropic"]; ok {
		t.Fatal("anthropic 不在配置文件里，fileIDs 不应包含它")
	}
	if !store.fileIDs["relay"] {
		t.Fatal("relay 在配置文件里，fileIDs 应包含它")
	}

	// 合并结果是只读的：不写盘就不该冒出新供应商
	reloaded, err := loadProviderConfig(cfgPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.entries) != 1 {
		t.Fatalf("合并不应改动配置文件: %d", len(reloaded.entries))
	}
}

func TestProviderRuntimeOnlyGuard(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	m := &AdminMux{renv: &RuntimeEnv{Home: dir, DataDir: dir}, opencode: &OpencodeManager{}}

	// 删除一个只存在于运行期的供应商：必须拒绝（它不在这个配置文件里）
	rec := httptest.NewRecorder()
	m.handleProviderDelete(rec, httptest.NewRequest(http.MethodPost, "/api/providers/delete", strings.NewReader(`{"id":"anthropic"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete runtime-only status = %d: %s", rec.Code, rec.Body.String())
	}

	// 创建一个与内置供应商同 id、且换了 id（previousId 不同）的条目：必须拒绝
	body := `{
	  "previousId": "openai-old",
	  "provider": {
	    "id": "openai", "name": "OpenAI", "protocol": "openai-chat",
	    "package": "@opencode/ai/providers/openai-compatible",
	    "baseURL": "https://api.openai.com/v1", "apiKey": "",
	    "apiKeySet": false, "models": [], "source": "runtime-only", "builtin": true
	  }
	}`
	rec = httptest.NewRecorder()
	m.handleProviderSave(rec, httptest.NewRequest(http.MethodPost, "/api/providers/save", strings.NewReader(body)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("save builtin status = %d: %s", rec.Code, rec.Body.String())
	}

	// 吸收：把运行期补进来的供应商按提交内容写进配置文件
	absorb := `{
	  "previousId": "anthropic",
	  "provider": {
	    "id": "anthropic", "name": "Anthropic", "protocol": "anthropic",
	    "package": "@opencode/ai/providers/anthropic-compatible",
	    "baseURL": "https://api.anthropic.com/v1", "apiKey": "sk-ant-1234567890",
	    "apiKeySet": true,
	    "models": [{"id":"claude-x","name":"Claude X","inputs":["text"],
	      "pricing":{"currency":"USD","rate":7.2,"multiplier":1,"input":3,"output":15}}],
	    "source": "runtime-only"
	  }
	}`
	rec = httptest.NewRecorder()
	m.handleProviderSave(rec, httptest.NewRequest(http.MethodPost, "/api/providers/save", strings.NewReader(absorb)))
	if rec.Code != 200 {
		t.Fatalf("absorb status = %d: %s", rec.Code, rec.Body.String())
	}
	store, err := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
	if err != nil {
		t.Fatal(err)
	}
	entry := store.find("anthropic")
	if entry == nil || entry.Source != "config" {
		t.Fatalf("吸收后应在配置文件里: %+v", entry)
	}
	if !entry.APIKeySet || len(entry.Models) != 1 {
		t.Fatalf("吸收后内容不对: %+v", entry)
	}
	if !store.fileIDs["anthropic"] {
		t.Fatal("吸收后 fileIDs 应包含 anthropic")
	}
}

// TestMergeRuntimeModelsFromModelAPI 覆盖 opencode 2.4.x 的真实口径：
// /api/provider 只有供应商（没有 models），模型全在 /api/model 里（cost 是数组、
// 推理档位在 variants、上下文/输出上限在 limit、输入模态在 capabilities.input）。
// 这是「通过其他方式添加的模型」能被控制台读到的关键路径。
func TestMergeRuntimeModelsFromModelAPI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	cfgPath := writeTemp(t, dir, "opencode.json", `{
	  "$schema": "https://opencode.ai/config.json",
	  "providers": {
	    "magpie": {
	      "name": "Magpie",
	      "package": "aisdk:@ai-sdk/openai-compatible",
	      "settings": {"baseURL": "http://127.0.0.1:3425/v1", "apiKey": "magpie"},
	      "models": {"cfg-model": {"name": "Configured", "limit": {"context": 100000}}}
	    }
	  }
	}`)
	store, err := loadProviderConfig(cfgPath, "")
	if err != nil {
		t.Fatal(err)
	}

	providers := []providerRuntimeEntry{
		{ID: "magpie", Name: "magpie", IntegrationID: ""},
		{ID: "opencode", Name: "OpenCode", IntegrationID: "opencode", Package: "@opencode/ai/providers/openai-compatible"},
	}
	models := []providerRuntimeModel{
		// 已有供应商：运行期多出来的模型 → 补进模型目录
		runtimeModel("magpie", "auto/deepseek-v4.1-flash", "DeepSeek V4.1 Flash", 1000000, 384000, 0.3, 1.2, []string{"text", "image"}, true),
		// 配置里已有的模型：运行期不得覆盖
		runtimeModel("magpie", "cfg-model", "Runtime Name", 1, 1, 9, 9, []string{"text"}, false),
		// 配置文件里没有的供应商（内置）：整条补进来，带模型
		runtimeModel("opencode", "flint-v1.1-free", "Flint 1.1 Free", 262144, 262144, 0, 0, []string{"text"}, false),
	}
	// 给 magpie 的运行期模型挂两个推理档位
	models[0].Variants = append(models[0].Variants, struct {
		ID       string `json:"id"`
		Settings struct {
			ReasoningEffort string `json:"reasoningEffort"`
		} `json:"settings"`
	}{ID: "low"})
	models[0].Variants[0].Settings.ReasoningEffort = "low"

	mergeRuntimeProviders(store, providers, models)

	magpie := store.find("magpie")
	if magpie == nil {
		t.Fatal("magpie 不见了")
	}
	if len(magpie.Models) != 2 {
		t.Fatalf("magpie 模型数 = %d, want 2", len(magpie.Models))
	}
	var flash *providerModel
	for i := range magpie.Models {
		if magpie.Models[i].ID == "auto/deepseek-v4.1-flash" {
			flash = &magpie.Models[i]
		}
	}
	if flash == nil || !flash.FromRuntime {
		t.Fatalf("运行期模型没补进来: %+v", magpie.Models)
	}
	if flash.Context != 1000000 || flash.MaxOutput != 384000 {
		t.Fatalf("上下文/输出上限 = %d/%d", flash.Context, flash.MaxOutput)
	}
	if strings.Join(flash.Inputs, ",") != "text,image" {
		t.Fatalf("输入模态 = %v", flash.Inputs)
	}
	if flash.Pricing.Input != 0.3 || flash.Pricing.Output != 1.2 || flash.Pricing.CacheRead != 0.0075 {
		t.Fatalf("价格 = %+v", flash.Pricing)
	}
	if !flash.Reasoning || len(flash.Tiers) != 1 || flash.Tiers[0].Level != "low" {
		t.Fatalf("推理 / 档位 = %v %+v", flash.Reasoning, flash.Tiers)
	}
	// 配置里已有的模型保持原样（名字、上限都不被运行期覆盖）
	cfgModel := magpie.Models[0]
	if cfgModel.ID != "cfg-model" || cfgModel.Name != "Configured" || cfgModel.Context != 100000 || cfgModel.FromRuntime {
		t.Fatalf("配置模型被改坏了: %+v", cfgModel)
	}

	builtin := store.find("opencode")
	if builtin == nil || builtin.Source != "runtime-only" || !builtin.Builtin {
		t.Fatalf("内置供应商 = %+v", builtin)
	}
	if len(builtin.Models) != 1 || builtin.Models[0].Context != 262144 {
		t.Fatalf("内置供应商模型 = %+v", builtin.Models)
	}
}

// runtimeModel 造一条 /api/model 口径的模型（cost 数组、cache 嵌套）。
func runtimeModel(pid, id, name string, ctx, out int64, in, outPrice float64, inputs []string, reasoning bool) providerRuntimeModel {
	var m providerRuntimeModel
	m.ProviderID = pid
	m.ID = id
	m.ModelID = id
	m.Name = name
	m.Limit.Context = ctx
	m.Limit.Output = out
	m.Capabilities.Input = inputs
	m.Capabilities.Reasoning = reasoning
	m.Cost = json.RawMessage(fmt.Sprintf(`[{"input":%v,"output":%v,"cache":{"read":%v,"write":0}}]`, in, outPrice, in/40))
	return m
}
