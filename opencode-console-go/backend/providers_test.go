package main

// providers_test.go —— providers.go 的读写与折算测试。
//
// 重点覆盖「改写用户配置」这类高风险路径：老 `provider` 块要能读出来并迁移到新的
// `providers` 块、密钥留空要沿用旧值、人民币 × 倍率要正确折成 USD、推理档位要在
// variants 与「档位 + API 参数值」之间来回转换，以及「没有配置文件时新建」。
// 在 Linux 上跑：go test ./...

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeFile(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, raw)
	}
	return doc
}

func TestProvidersReadLegacyAndMigrate(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "opencode.json")
	pricingPath := filepath.Join(dir, "provider-pricing.json")
	writeTemp(t, dir, "opencode.json", `{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "acme": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Acme",
      "options": { "baseURL": "https://acme.example/v1", "apiKey": "sk-1234567890abcd", "setCacheKey": true },
      "models": {
        "m1": { "name": "M1", "family": "x", "limit": { "context": 1000, "output": 100 }, "cost": { "input": 1, "output": 2, "cache_read": 0.1 } }
      }
    }
  },
  "theme": "dark"
}`)

	store, err := loadProviderConfig(cfgPath, pricingPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.entries) != 1 {
		t.Fatalf("entries = %d", len(store.entries))
	}
	p := store.entries[0]
	if !p.Legacy {
		t.Fatalf("legacy flag not set: %+v", p)
	}
	if p.APIKey != "sk-••••abcd" {
		t.Fatalf("mask = %q", p.APIKey)
	}
	if p.Protocol != "openai-chat" || len(p.Models) != 1 {
		t.Fatalf("provider = %+v", p)
	}
	if p.Models[0].Pricing.Input != 1 || p.Models[0].Pricing.CacheRead != 0.1 {
		t.Fatalf("cost = %+v", p.Models[0].Pricing)
	}

	// 迁移到新块：改名、改价、加档位、加一个模型
	store.style = providerStyleNative
	p.ID = "Acme2"
	p.Name = "Acme 2"
	p.APIKey = ""
	p.Protocol = "openai-chat"
	p.Package = providerPackageFor(p.Protocol, store.style, p.Package)
	p.Models[0].Reasoning = true
	p.Models[0].Tiers = []providerReasoningTier{{Level: "low", Value: "none"}, {Level: "high", Value: "high"}}
	p.Models = append(p.Models, providerModel{
		ID: "m2", Name: "M2", Context: 2000, MaxOutput: 200, Inputs: []string{"text", "image"},
		Pricing: providerPricing{Currency: "CNY", Rate: 7.2, Multiplier: 2, Input: 3.6, Output: 7.2, CacheRead: 0.36},
	})
	if err := validateProviderEntry(p); err != nil {
		t.Fatal(err)
	}
	if err := store.saveProvider(p, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := store.write(pricingPath); err != nil {
		t.Fatal(err)
	}

	doc := decodeFile(t, cfgPath)
	if doc["theme"] != "dark" {
		t.Fatalf("unknown top-level key lost: %v", doc)
	}
	if _, ok := doc["provider"]; ok {
		t.Fatalf("legacy block should be emptied after migration: %v", doc["provider"])
	}
	providers := doc["providers"].(map[string]interface{})
	entry := providers["Acme2"].(map[string]interface{})
	if entry["package"] != "@opencode/ai/providers/openai-compatible" {
		t.Fatalf("package = %v", entry["package"])
	}
	if _, ok := entry["npm"]; ok {
		t.Fatalf("npm should be dropped after migration")
	}
	settings := entry["settings"].(map[string]interface{})
	if settings["apiKey"] != "sk-1234567890abcd" {
		t.Fatalf("api key should be preserved: %v", settings)
	}
	if settings["setCacheKey"] != true {
		t.Fatalf("extra settings should be preserved: %v", settings)
	}
	models := entry["models"].(map[string]interface{})
	m1 := models["m1"].(map[string]interface{})
	if m1["family"] != "x" {
		t.Fatalf("model unknown field lost: %v", m1)
	}
	variants := m1["variants"].([]interface{})
	if len(variants) != 2 {
		t.Fatalf("variants = %v", variants)
	}
	first := variants[0].(map[string]interface{})
	if first["id"] != "low" {
		t.Fatalf("variant id = %v", first)
	}
	if got := first["settings"].(map[string]interface{})["reasoningEffort"]; got != "none" {
		t.Fatalf("variant value = %v", got)
	}
	m2cost := models["m2"].(map[string]interface{})["cost"].(map[string]interface{})
	// 3.6 CNY × 2 ÷ 7.2 = 1 USD
	if m2cost["input"].(float64) != 1 {
		t.Fatalf("cny cost input = %v", m2cost["input"])
	}
	if _, ok := m2cost["cache_read"]; ok {
		t.Fatalf("new format must use cost.cache.read: %v", m2cost)
	}
}

func TestProvidersReadVariants(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "opencode.json")
	writeTemp(t, dir, "opencode.json", `{
  "$schema": "https://opencode.ai/config.json",
  "providers": {
    "gw": {
      "name": "GW",
      "package": "@opencode/ai/providers/anthropic-compatible",
      "settings": { "baseURL": "https://gw.example/v1", "apiKey": "sk-abcdefgh" },
      "models": {
        "claude-x": {
          "modelID": "claude-x", "name": "Claude X", "limit": {"context": 200000, "output": 64000},
          "capabilities": {"input": ["text","image"], "output": ["text"], "reasoning": {"supported": true}},
          "variants": [
            {"id": "low", "settings": {"reasoningEffort": "low"}},
            {"id": "high", "settings": {"reasoningEffort": "high"}}
          ],
          "cost": {"input": 3, "output": 15, "cache": {"read": 0.3, "write": 3.75}}
        }
      }
    }
  }
}`)
	store, err := loadProviderConfig(cfgPath, filepath.Join(dir, "pricing.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := store.entries[0]
	if p.Protocol != "anthropic" || p.Legacy {
		t.Fatalf("provider = %+v", p)
	}
	m := p.Models[0]
	if !m.Reasoning || len(m.Tiers) != 2 || m.Inputs[1] != "image" || m.Context != 200000 {
		t.Fatalf("model = %+v", m)
	}
	if m.Tiers[1].Level != "high" || m.Tiers[1].Value != "high" {
		t.Fatalf("tiers = %+v", m.Tiers)
	}
	if m.Pricing.CacheWrite != 3.75 {
		t.Fatalf("cost = %+v", m.Pricing)
	}
}

func TestProvidersCreateFromScratch(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "conf", "opencode.json")
	pricingPath := filepath.Join(dir, "provider-pricing.json")
	store, err := loadProviderConfig(cfgPath, pricingPath)
	if err != nil {
		t.Fatal(err)
	}
	store.style = providerStyleNative
	p := &providerEntry{
		ID: "relay", Name: "中转站", Protocol: "openai-chat",
		BaseURL: "https://relay.example/v1", APIKey: "sk-test",
		Models: []providerModel{{
			ID: "deepseek-ai/DeepSeek-V4.1-Fla", Name: "Flash", Context: 1000000, MaxOutput: 128000,
			Inputs: []string{"text", "image"}, Reasoning: true,
			Tiers:   []providerReasoningTier{{Level: "off", Value: "none"}, {Level: "low", Value: ""}},
			Pricing: providerPricing{Currency: "USD", Multiplier: 1, Input: 0.3, CacheRead: 0.006, Output: 1.2},
		}},
	}
	p.Package = providerPackageFor(p.Protocol, store.style, "")
	if err := validateProviderEntry(p); err != nil {
		t.Fatal(err)
	}
	if err := store.saveProvider(p, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.write(pricingPath); err != nil {
		t.Fatal(err)
	}
	doc := decodeFile(t, cfgPath)
	if doc["$schema"] != "https://opencode.ai/config.json" {
		t.Fatalf("missing schema: %v", doc)
	}
	model := doc["providers"].(map[string]interface{})["relay"].(map[string]interface{})["models"].(map[string]interface{})["deepseek-ai/DeepSeek-V4.1-Fla"].(map[string]interface{})
	variants := model["variants"].([]interface{})
	if len(variants) != 2 {
		t.Fatalf("variants = %v", variants)
	}
	// value 为空的档位只写 id，不写 settings
	if _, ok := variants[1].(map[string]interface{})["settings"]; ok {
		t.Fatalf("empty tier value should omit settings: %v", variants[1])
	}

	// 再读一次：价格来自 pricing 文件，生效价与写入一致
	store2, err := loadProviderConfig(cfgPath, pricingPath)
	if err != nil {
		t.Fatal(err)
	}
	if store2.entries[0].Models[0].Pricing.Output != 1.2 {
		t.Fatalf("pricing lost: %+v", store2.entries[0].Models[0].Pricing)
	}
	if store2.entries[0].Models[0].Effective.Output != 1.2 {
		t.Fatalf("effective = %+v", store2.entries[0].Models[0].Effective)
	}
	// 删除
	if err := store2.deleteProvider("relay"); err != nil {
		t.Fatal(err)
	}
	if err := store2.write(pricingPath); err != nil {
		t.Fatal(err)
	}
	doc = decodeFile(t, cfgPath)
	if len(doc["providers"].(map[string]interface{})) != 0 {
		t.Fatalf("delete failed: %v", doc["providers"])
	}
}

func TestPricingNormalization(t *testing.T) {
	p := providerPricing{Currency: "cny", Rate: 0, Multiplier: 0, Input: 7.2, Output: 14.4}
	eff := p.effectiveUSD()
	if eff.Input != 1 || eff.Output != 2 {
		t.Fatalf("effective = %+v", eff)
	}
	if p.normalized().Multiplier != 1 || p.normalized().Rate != 7.2 {
		t.Fatalf("normalize = %+v", p.normalized())
	}
}

func TestStyleFromVersion(t *testing.T) {
	cases := map[string]string{
		"2.0.0":         providerStyleAISDK,
		"2.1.9":         providerStyleAISDK,
		"2.2.0":         providerStyleNative,
		"2.3.0-alpha.1": providerStyleNative,
		"2.4.1":         providerStyleNative,
		"v2.4.1":        providerStyleNative,
		"not-a-version": "",
	}
	for version, want := range cases {
		if got := styleFromVersion(version); got != want {
			t.Fatalf("styleFromVersion(%q) = %q, want %q", version, got, want)
		}
	}
}

func TestStripJSONC(t *testing.T) {
	src := `{
  // 注释
  "a": "b, // 不是注释",
  /* 块注释 */
  "list": [1, 2, 3,],
}`
	cleaned, _ := providerStripJSONC([]byte(src))
	var v map[string]interface{}
	if err := json.Unmarshal(cleaned, &v); err != nil {
		t.Fatalf("cleaned json invalid: %v\n%s", err, cleaned)
	}
	if v["a"] != "b, // 不是注释" {
		t.Fatalf("string content damaged: %v", v["a"])
	}
	if len(v["list"].([]interface{})) != 3 {
		t.Fatalf("list = %v", v["list"])
	}
}

// TestProviderHTTPFlow 走一遍界面真正会发的请求（字段名必须与前端 ProviderEntry 对齐）：
// GET 列表 → POST 保存 → 校验掩码与写盘 → 再保存（密钥沿用）→ POST 删除。
func TestProviderHTTPFlow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	m := &AdminMux{renv: &RuntimeEnv{Home: dir, DataDir: dir}, opencode: &OpencodeManager{}}

	rec := httptest.NewRecorder()
	m.handleProviders(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
	if rec.Code != 200 {
		t.Fatalf("GET status = %d: %s", rec.Code, rec.Body.String())
	}
	var initial providersPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.OK != true || len(initial.Providers) != 0 {
		t.Fatalf("initial = %+v", initial)
	}

	body := `{
	  "previousId": "",
	  "provider": {
	    "id": "Relay-A",
	    "name": "中转站",
	    "protocol": "openai-chat",
	    "package": "@ai-sdk/openai-compatible",
	    "baseURL": "https://relay.example/v1",
	    "apiKey": "sk-verysecret-1234",
	    "apiKeySet": false,
	    "models": [{
	      "id": "deepseek-ai/DeepSeek-V4.1-Fla",
	      "name": "Flash",
	      "context": 1000000,
	      "maxOutput": 128000,
	      "inputs": ["text", "image"],
	      "reasoning": true,
	      "tiers": [{"level":"low","value":"low"},{"level":"high","value":"high"}],
	      "pricing": {"currency":"USD","rate":7.2,"multiplier":1,"input":0.3,"cacheRead":0.006,"cacheWrite":0,"output":1.2},
	      "effective": {"currency":"USD","rate":7.2,"multiplier":1,"input":0,"cacheRead":0,"cacheWrite":0,"output":0}
	    }]
	  }
	}`
	rec = httptest.NewRecorder()
	m.handleProviderSave(rec, httptest.NewRequest(http.MethodPost, "/api/providers/save", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("POST status = %d: %s", rec.Code, rec.Body.String())
	}
	var saved providersPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Providers) != 1 {
		t.Fatalf("saved = %+v", saved)
	}
	got := saved.Providers[0]
	// Provider ID 允许大写：不再强制小写字母开头
	if got.ID != "Relay-A" || got.Protocol != "openai-chat" {
		t.Fatalf("provider = %+v", got)
	}
	if strings.Contains(got.APIKey, "verysecret") {
		t.Fatalf("api key leaked: %q", got.APIKey)
	}
	if !got.APIKeySet {
		t.Fatalf("apiKeySet should be true after save")
	}
	if got.Models[0].Effective.Input != 0.3 || got.Models[0].Effective.Output != 1.2 {
		t.Fatalf("effective = %+v", got.Models[0].Effective)
	}

	// 再保存一次：密钥回传掩码必须沿用旧值
	reuse := strings.Replace(body, `"sk-verysecret-1234"`, `"sk-••••1234"`, 1)
	reuse = strings.Replace(reuse, `"previousId": ""`, `"previousId": "Relay-A"`, 1)
	rec = httptest.NewRecorder()
	m.handleProviderSave(rec, httptest.NewRequest(http.MethodPost, "/api/providers/save", strings.NewReader(reuse)))
	if rec.Code != 200 {
		t.Fatalf("POST reuse status = %d: %s", rec.Code, rec.Body.String())
	}
	store, err := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := parseOrderedObject(store.providers.vals["Relay-A"])
	settings, _, _ := obj.object("settings")
	if settings == nil || rawString(settings, "apiKey") != "sk-verysecret-1234" {
		t.Fatalf("api key not preserved: %+v", settings)
	}

	// 删除
	rec = httptest.NewRecorder()
	m.handleProviderDelete(rec, httptest.NewRequest(http.MethodPost, "/api/providers/delete", strings.NewReader(`{"id":"Relay-A"}`)))
	if rec.Code != 200 {
		t.Fatalf("DELETE status = %d: %s", rec.Code, rec.Body.String())
	}
	store, err = loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(store.entries) != 0 {
		t.Fatalf("delete failed: %+v", store.entries)
	}
}

func TestProviderSlicesNeverNil(t *testing.T) {
	obj, err := parseOrderedObject([]byte("{\"name\":\"M1\"}"))
	if err != nil {
		t.Fatal(err)
	}
	model := parseProviderModel("m1", obj, true)
	raw, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\"tiers\":[]") {
		t.Fatalf("tiers should marshal as empty array, got %s", raw)
	}
	entryObj, err := parseOrderedObject([]byte("{\"name\":\"P1\"}"))
	if err != nil {
		t.Fatal(err)
	}
	entry := parseProviderEntry("p1", entryObj, true)
	rawEntry, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEntry), "\"models\":[]") {
		t.Fatalf("models should marshal as empty array, got %s", rawEntry)
	}
}
