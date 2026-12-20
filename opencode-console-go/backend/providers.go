package main

// providers.go —— 「模型供应商」插件（opencode-fnos-provider）的后端实现。
//
// 控制台的「OpenCode 设置」页只负责 opencode 服务本身的事（配对、局域网、工作目录），
// 供应商（provider）配置一直只能手改配置文件。本文件把这件事搬到界面上：增删改供应商、
// 同步模型目录、给每个模型标价（含倍率）、配置推理档位。
//
// # 配置形态（两代，差别在 package 名）
//
//	老（2.0 / 2.1）: "providers": {"<id>": {"package": "aisdk:@ai-sdk/…", "settings": {…}}}
//	新（2.2+ / 2.4）: "providers": {"<id>": {"package": "@opencode/ai/providers/…", "settings": {…}}}
//
// 还有更老的 `"provider": {"<id>": {"npm": "@ai-sdk/…", "options": {…}}}`（schema 里已标
// deprecated）：2.4 起**整块被忽略**，2.0/2.1 还能读。实测矩阵（用官方二进制跑的）：
//
//	版本    | providers+aisdk | providers+@opencode/ai | provider+legacy
//	2.0.0   | 可用            | 供应商消失             | 可用
//	2.1.0   | 可用            | 供应商消失             | 可用
//	2.2.0   | 可用            | 可用                   | 可用
//	2.3.0   | 可用（归一成新包）| 可用                   | 可用
//	2.4.1   | 供应商消失      | 可用                   | 供应商消失
//
// 所以写入时**必须按运行版本选包名**，写错的表现就是「界面上加了，opencode 里什么都没有」。
// 本文件的判定顺序：
//  1. 向运行中的 opencode 问一次 `/api/provider`，看它内置 provider 的 package 前缀
//     （最可靠，跨版本；opencode 没跑或拿不到凭据时跳过）；
//  2. 已安装版本号：>= 2.2.0 用新包名，否则用 aisdk；
//  3. 配置文件里已有供应商的包名前缀；
//  4. 兜底新包名（当前官方文档的写法）。
//
// 无论哪种版本，写入位置统一是 `providers` 块；老 `provider` 块只读（用于显示旧配置），
// 保存同名供应商时会把它从老块里删掉，避免两份配置打架。
//
// # 价格与倍率
//
// opencode 的模型价格是 USD / 每百万 token，没有「倍率」概念。界面上的「基础价 × 倍率
// （可选人民币）」折算成 USD 后写进配置的 cost；基础价、币种、汇率、倍率另存控制台的
// provider-pricing.json（DataDir，0600）。
//
// # 安全
//
// opencode 自己要从配置里读密钥，所以 apiKey 只能明文落盘。接口层面：读接口只返回掩码，
// 保存时留空或回传掩码表示「保持原密钥」。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// providerPricingFileName 是控制台侧价格元数据的落盘文件（与 config.json 同级）。
	providerPricingFileName = "provider-pricing.json"
	// providerPricingFileVersion 是价格文件的格式版本。
	providerPricingFileVersion = 1
	// providerPricingDefaultRate 是人民币折算的默认汇率（1 USD = ? CNY）。界面可改，落盘保存。
	providerPricingDefaultRate = 7.2
	// providerMaxProviders / providerMaxModels / providerMaxTiers 是保存时的数量上限。
	providerMaxProviders = 64
	providerMaxModels    = 200
	providerMaxTiers     = 8
	// providerStyleNative / providerStyleAISDK 是两代运行时包名风格。
	providerStyleNative = "native"
	providerStyleAISDK  = "aisdk"
	// providerConfigJSON / providerConfigJSONC 是 opencode 会读的两个文件名。
	providerConfigJSON  = "opencode.json"
	providerConfigJSONC = "opencode.jsonc"
	// providerWriteBlock / providerLegacyBlock 是配置文件里的两个供应商块键名。
	providerWriteBlock  = "providers"
	providerLegacyBlock = "provider"
)

// providerIDRe 只挡掉会破坏引用与 JSON 的字符：/（provider/model 分隔符）、#（variant 分隔符）、
// 空白、引号、反斜杠。大小写与前缀**不做限制** —— 用户想写 acme、Acme、123-acme 都可以。
var providerIDRe = regexp.MustCompile(`^[^\s/#\\"']{1,64}$`)

// providerModelIDRe 允许中转站常见的带命名空间的模型 ID（如 deepseek-ai/DeepSeek-V4.1-Fla）。
var providerModelIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+~-]{0,199}$`)

// providerTierRe 限定推理档位名（写入 variants[].id）。
var providerTierRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,23}$`)

// providerPackageRe 限定「其它适配器」的包名，用于保留手写配置里的非标准适配器。
var providerPackageRe = regexp.MustCompile(`^@?[A-Za-z0-9][A-Za-z0-9._-]*(?:/[A-Za-z0-9][A-Za-z0-9._/-]*)?$`)

// providerPackages 是「API 协议」到运行时包名的映射，按两代风格各一份。
//
// 新包名取自官方文档（https://opencode.ai/docs/providers/#packages）；
// 老包名是 2.0/2.1 认识的 aisdk:* 形态。
var providerPackages = map[string]map[string]string{
	providerStyleNative: {
		"openai-chat":      "@opencode/ai/providers/openai-compatible",
		"openai-responses": "@opencode/ai/providers/openai-compatible/responses",
		"anthropic":        "@opencode/ai/providers/anthropic-compatible",
		"gemini":           "@opencode/ai/providers/google",
	},
	providerStyleAISDK: {
		"openai-chat":      "aisdk:@ai-sdk/openai-compatible",
		"openai-responses": "aisdk:@ai-sdk/openai",
		"anthropic":        "aisdk:@ai-sdk/anthropic",
		"gemini":           "aisdk:@ai-sdk/google",
	},
}

// providerProtocolOrder 是界面的选项顺序（也是读取时反查的顺序）。
var providerProtocolOrder = []string{"openai-chat", "openai-responses", "anthropic", "gemini"}

// providerWriteMu 串行化配置文件 + 价格文件的读改写：两个保存请求并发交错会丢改动。
var providerWriteMu sync.Mutex

// providerReasoningTier 是一个推理档位：档位名 + 该档位发给 API 的参数值。
type providerReasoningTier struct {
	Level string `json:"level"`
	Value string `json:"value"`
}

// providerPricing 是一个模型的价格设置（基础价 + 记账口径）。
type providerPricing struct {
	Currency   string  `json:"currency"`
	Rate       float64 `json:"rate,omitempty"`
	Multiplier float64 `json:"multiplier"`
	Input      float64 `json:"input"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Output     float64 `json:"output"`
}

// providerModel 是界面用的模型条目（也是保存请求里的模型条目）。
type providerModel struct {
	ID        string                  `json:"id"`
	Name      string                  `json:"name"`
	Context   int64                   `json:"context"`
	MaxOutput int64                   `json:"maxOutput"`
	Inputs    []string                `json:"inputs"`
	Reasoning bool                    `json:"reasoning"`
	Tiers     []providerReasoningTier `json:"tiers"`
	Pricing   providerPricing         `json:"pricing"`
	// Effective 是折算后的生效价（USD / 百万 token），只读：由 Pricing 算出，
	// 同时就是写进配置的 cost。
	Effective providerPricing `json:"effective"`
	// raw 是该模型在配置里的原始字段（保存时保留 name/limit/… 之外的未知键）。
	raw *orderedObject `json:"-"`
	// exists 表示这个模型在配置文件里已经存在（决定 raw 是否可用）。
	exists bool `json:"-"`
	// FromRuntime 表示这个模型是运行中的 opencode 有、但配置文件没写（别处添加或内置），
	// 只在界面展示；下次保存该供应商时会按提交内容写进配置（等于「吸收」）。
	FromRuntime bool `json:"fromRuntime,omitempty"`
}

// providerEntry 是界面用的供应商条目（也是保存请求里的供应商条目）。
type providerEntry struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Protocol  string          `json:"protocol"`
	Package   string          `json:"package"`
	BaseURL   string          `json:"baseURL"`
	APIKey    string          `json:"apiKey"` // 读接口里是掩码；保存时留空/回传掩码表示不改
	APIKeySet bool            `json:"apiKeySet"`
	Models    []providerModel `json:"models"`
	// Legacy 表示这条来自老 `provider` 块（2.4 起不再被 opencode 读取）。
	Legacy bool           `json:"legacy,omitempty"`
	raw    *orderedObject `json:"-"`
	// Source 是这条供应商的实际来源（读接口才填）：
	//   config       配置文件 providers 块
	//   legacy       配置文件老 provider 块
	//   runtime-only 运行中的 opencode 有它、配置文件里没有（别处添加 / 内置）
	// 保存时回传它，后端据此拒绝「把内置供应商影子写进配置」。
	Source string `json:"source,omitempty"`
	// Builtin 表示 opencode 内置供应商（有它自己的适配器与鉴权，写进配置通常是错的）。
	Builtin bool `json:"builtin,omitempty"`
}

// providersPayload 是 GET /api/providers 的响应。
type providersPayload struct {
	OK              bool             `json:"ok"`
	Path            string           `json:"path"`
	Format          string           `json:"format"`
	Style           string           `json:"style"`
	Providers       []*providerEntry `json:"providers"`
	Running         bool             `json:"running"`
	RestartRequired bool             `json:"restartRequired"`
}

// providerPricingFile 是价格元数据的磁盘格式：供应商 id → 模型 id → 价格。
type providerPricingFile struct {
	Version   int                                   `json:"version"`
	Providers map[string]map[string]providerPricing `json:"providers,omitempty"`
}

// ---------- 路径与文件读写 ----------

// providerConfigPath 返回 opencode 实际读取的配置文件路径。
//
// 优先级：OPENCODE_CONFIG > $XDG_CONFIG_HOME/opencode/{opencode.json,opencode.jsonc} >
// $HOME/.config/opencode/…。两个文件 opencode 都会读（实测会合并），优先编辑已经存在的
// `.json`，没有则用 `.jsonc`，都不存在时新建 `.json`。
func providerConfigPathForHome(home string) string {
	if p := strings.TrimSpace(os.Getenv("OPENCODE_CONFIG")); p != "" {
		return p
	}
	base := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if base == "" {
		home = strings.TrimSpace(home)
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	dir := filepath.Join(base, "opencode")
	for _, name := range []string{providerConfigJSON, providerConfigJSONC} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return filepath.Join(dir, providerConfigJSON)
}

func (m *AdminMux) providerConfigPath() string {
	home := ""
	if m.renv != nil {
		home = m.renv.Home
	}
	return providerConfigPathForHome(home)
}

// providerConfigAccessError 表示配置文件存在但当前用户读不到（多数是文件由别的
// 应用用户创建、权限只给了它自己，例如 Magpie 控制台以 magpieconsole 写入）。
// 单独成类型是为了让接口返回可执行的权限提示，而不是一条裸的 permission denied。
type providerConfigAccessError struct {
	Path string
	Err  error
}

func (e *providerConfigAccessError) Error() string {
	return fmt.Sprintf("读取配置文件失败：%v", e.Err)
}

func (e *providerConfigAccessError) Unwrap() error { return e.Err }

// writeProviderConfigError 把配置读取错误写回接口：权限类错误带 code + 路径，
// 前端据此显示双语提示；其余保持原来的 500 文本。
func writeProviderConfigError(w http.ResponseWriter, err error) {
	var pe *providerConfigAccessError
	if errors.As(err, &pe) {
		writeErrU(w, http.StatusInternalServerError, "err_provider_config_permission",
			"无法读写 OpenCode 配置文件 %s：%v。请确认控制台与 OpenCode 的运行用户对该文件有读写权限",
			"path", pe.Path, "detail", pe.Err.Error())
		return
	}
	writeErr(w, err.Error(), http.StatusInternalServerError)
}

// ensureProviderConfigWritable 在控制台启动时检查 opencode 配置文件能否被当前
// 用户读写。常见故障：配置由其它应用（如 Magpie 控制台，以 magpieconsole 身份）
// 创建，属主不是控制台用户、组里也没有控制台用户（如 0750 magpieconsole:AppUsers），
// 于是 OpenCode 自己改配置时 PATCH /api/experimental/config 报 500，控制台的供应商
// 页也读不到或存不了。
//
// 能读到但写不了、且目录允许创建临时文件时：控制台用自己的身份原子重写一份（属主
// 变成当前用户），并用 setfacl 保留原属主的读写权限，之后控制台与 OpenCode 都能写。
// 读都读不到（如 0750 且当前用户不在属组）时无法自行修复，只记录一条可执行的错误，
// 需要管理员给当前用户补 ACL/权限。已经是可读写状态时什么都不做、也不打日志。
func ensureProviderConfigWritable(home string) {
	path := providerConfigPathForHome(home)
	if path == "" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logWarn("[providers] 检查配置文件 %s 失败：%v", path, err)
		}
		return
	}
	if !st.Mode().IsRegular() {
		return
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err == nil {
		f.Close()
		return
	}
	if !errors.Is(err, iofs.ErrPermission) {
		logWarn("[providers] 检查配置文件可写性失败 %s：%v", path, err)
		return
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	euid := os.Geteuid()
	if int(sys.Uid) == euid {
		logWarn("[providers] 配置文件 %s 对当前用户只读（owner uid=%d, mode=%04o）；请给当前用户写权限",
			path, euid, st.Mode().Perm())
		return
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		logError("[providers] 配置文件 %s 不可读写（owner uid=%d, current uid=%d）：%v；请用 sudo setfacl -m u:%d:rw- %s（并检查所在目录可写）",
			path, sys.Uid, euid, rerr, euid, path)
		return
	}
	if aerr := adoptProviderConfig(path, raw, st, sys.Uid); aerr != nil {
		logError("[providers] 接管配置文件 %s 失败（owner uid=%d, current uid=%d）：%v",
			path, sys.Uid, euid, aerr)
		return
	}
	logInfo("[providers] 已接管配置文件 %s：原属主 uid=%d 保留访问，当前 uid=%d 可读写",
		path, sys.Uid, euid)
}

// setfaclPath 找到 ACL 工具：优先 PATH，其次 FnOS 常见绝对路径。服务进程环境里
// PATH 偶尔被裁剪得很短，不能因此让接管在「已建好临时文件」后才失败。
func setfaclPath() string {
	if p, err := exec.LookPath("setfacl"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/bin/setfacl", "/bin/setfacl", "/usr/sbin/setfacl", "/sbin/setfacl"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "setfacl"
}

// adoptProviderConfig 以当前用户原子重写配置文件，让当前用户成为属主；同时在
// 新文件上给原属主加 ACL（rwx，与原 0750 属主权限一致），避免把别的应用挡在外面。
// 只有 setfacl 成功后才 rename；失败则保留原文件并返回错误。
func adoptProviderConfig(path string, raw []byte, st os.FileInfo, oldUID uint32) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".opencode-providers-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%v", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("写入配置失败：%v", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("写入配置失败：%v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入配置失败：%v", err)
	}
	// 新属主至少要有读写权限；其余权限位沿用旧文件，实际生效权限还会受 ACL mask 影响。
	perm := st.Mode().Perm() | 0o600
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("设置配置权限失败：%v", err)
	}
	if out, err := exec.Command(setfaclPath(), "-m", "u:"+strconv.FormatUint(uint64(oldUID), 10)+":rwx", tmpName).CombinedOutput(); err != nil {
		return fmt.Errorf("保留原属主权限失败（setfacl）：%v %s", err, strings.TrimSpace(string(out)))
	}
	if len(raw) > 0 {
		_ = os.WriteFile(path+".provider-bak", raw, 0o600)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换配置失败：%v", err)
	}
	return nil
}

// providerPricingPath 返回控制台侧价格文件的路径。
func (m *AdminMux) providerPricingPath() string {
	if m.renv == nil || m.renv.DataDir == "" {
		return ""
	}
	return filepath.Join(m.renv.DataDir, providerPricingFileName)
}

// providerConfigStore 是一次读取的完整快照。
type providerConfigStore struct {
	path        string
	doc         *orderedObject
	providers   *orderedObject // 写入目标（也是读取的优先来源）
	legacy      *orderedObject // 老 provider 块，只读 + 保存时清理同名项
	legacyDirty bool
	entries     []*providerEntry
	pricing     providerPricingFile
	// fileIDs 是配置文件里**真实存在**的供应商 id（providers 块 + 老 provider 块）。
	// 运行期补进来的条目（source=runtime-only）不在其中：它们是 opencode 从别处带来的，
	// 不该因为一次无关保存就被「影子写进」配置文件。
	fileIDs map[string]bool
	// style 由调用方按「运行中的 opencode / 版本」写入，决定保存时用哪代包名。
	style string
}

// loadProviderConfig 读取配置文件与价格文件。配置不存在时返回一份空文档（保存会新建）。
func loadProviderConfig(path, pricingPath string) (*providerConfigStore, error) {
	if path == "" {
		return nil, fmt.Errorf("找不到 opencode 配置目录")
	}
	store := &providerConfigStore{
		path:      path,
		doc:       newOrderedObject(),
		providers: newOrderedObject(),
		style:     providerStyleNative,
		pricing: providerPricingFile{
			Version:   providerPricingFileVersion,
			Providers: map[string]map[string]providerPricing{},
		},
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		doc, perr := parseOrderedObject(raw)
		if perr != nil {
			// .jsonc 带注释 / 尾随逗号是官方文档里的写法：剥掉注释再解析一次。
			if cleaned, ok := providerStripJSONC(raw); ok {
				doc, perr = parseOrderedObject(cleaned)
			}
		}
		if perr != nil {
			return nil, fmt.Errorf("配置文件解析失败（不是合法 JSON/JSONC）：%v", perr)
		}
		store.doc = doc
	case os.IsNotExist(err):
		store.doc.set("$schema", []byte(`"https://opencode.ai/config.json"`))
	default:
		if errors.Is(err, iofs.ErrPermission) {
			return nil, &providerConfigAccessError{Path: path, Err: err}
		}
		return nil, fmt.Errorf("读取配置文件失败：%v", err)
	}
	if b, ok, _ := store.doc.object(providerWriteBlock); ok && b != nil {
		store.providers = b
	}
	if b, ok, _ := store.doc.object(providerLegacyBlock); ok && b != nil {
		store.legacy = b
	}
	if err := loadProviderPricing(pricingPath, &store.pricing); err != nil {
		return nil, err
	}
	store.fileIDs = map[string]bool{}
	seen := map[string]bool{}
	for _, id := range store.providers.keys {
		store.fileIDs[id] = true
		obj, err := parseOrderedObject(store.providers.vals[id])
		if err != nil {
			logWarn("[providers] skip unparsable provider %q: %v", id, err)
			continue
		}
		entry := parseProviderEntry(id, obj, true)
		entry.Source = "config"
		applyPricing(&entry.Models, store.pricing.Providers[id])
		store.entries = append(store.entries, entry)
		seen[id] = true
	}
	if store.legacy != nil {
		for _, id := range store.legacy.keys {
			store.fileIDs[id] = true
			if seen[id] {
				continue
			}
			obj, err := parseOrderedObject(store.legacy.vals[id])
			if err != nil {
				logWarn("[providers] skip unparsable legacy provider %q: %v", id, err)
				continue
			}
			entry := parseProviderEntry(id, obj, false)
			entry.Legacy = true
			entry.Source = "legacy"
			applyPricing(&entry.Models, store.pricing.Providers[id])
			store.entries = append(store.entries, entry)
		}
	}
	return store, nil
}

// loadProviderPricing 读价格文件；缺失或损坏时退回空表（价格可以重建，不该阻断供应商管理）。
func loadProviderPricing(path string, out *providerPricingFile) error {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取价格配置失败：%v", err)
	}
	var file providerPricingFile
	if err := json.Unmarshal(raw, &file); err != nil {
		logWarn("[providers] ignore broken pricing file %s: %v", path, err)
		return nil
	}
	if file.Providers != nil {
		out.Providers = file.Providers
	}
	if file.Version > 0 {
		out.Version = file.Version
	}
	return nil
}

// find 按 id 找供应商（找不到返回 nil）。
func (s *providerConfigStore) find(id string) *providerEntry {
	for _, e := range s.entries {
		if e.ID == id {
			return e
		}
	}
	return nil
}

// saveProvider 写入一个供应商（新建或修改）。previousID 非空且与 p.ID 不同时表示改名。
func (s *providerConfigStore) saveProvider(p *providerEntry, previousID string) error {
	if len(s.entries) >= providerMaxProviders && s.find(p.ID) == nil {
		return fmt.Errorf("供应商数量已达上限（%d）", providerMaxProviders)
	}
	prevRaw := (*orderedObject)(nil)
	for _, id := range []string{p.ID, previousID} {
		if id == "" {
			continue
		}
		if raw, ok := s.providers.vals[id]; ok {
			prevRaw, _ = parseOrderedObject(raw)
			break
		}
		if s.legacy != nil {
			if raw, ok := s.legacy.vals[id]; ok {
				prevRaw, _ = parseOrderedObject(raw)
				break
			}
		}
	}

	obj := newOrderedObject()
	if prevRaw != nil {
		for _, k := range prevRaw.keys {
			obj.set(k, prevRaw.vals[k])
		}
	}
	obj.set("name", mustJSON(p.Name))
	obj.set("package", mustJSON(p.Package))
	// 老写法的键：迁到新块后必须删掉，否则同一个供应商身上挂着两套字段。
	obj.del("npm")
	obj.del("options")

	settings, ok, err := obj.object("settings")
	if err != nil || !ok || settings == nil {
		settings = newOrderedObject()
	}
	// 老块迁移：options 里的未知字段（setCacheKey / headers / …）搬进 settings，
	// baseURL/apiKey 随后由本次提交覆盖。npm/options 两个旧键在下面统一删掉。
	if prevRaw != nil {
		if options, ok, _ := prevRaw.object("options"); ok && options != nil {
			for _, k := range options.keys {
				if k == "baseURL" || k == "apiKey" {
					continue
				}
				if _, exists := settings.vals[k]; !exists {
					settings.set(k, options.vals[k])
				}
			}
		}
	}
	settings.set("baseURL", mustJSON(p.BaseURL))
	apiKey := strings.TrimSpace(p.APIKey)
	if apiKey == "" || strings.Contains(apiKey, "••") {
		// 空值或掩码回传 = 「保持原密钥」。沿用逻辑放在 store 层：HTTP 与内部调用行为一致。
		if prevRaw != nil {
			if prevSettings, ok, _ := prevRaw.object("settings"); ok && prevSettings != nil && rawString(prevSettings, "apiKey") != "" {
				apiKey = rawString(prevSettings, "apiKey")
			} else if prevOptions, ok, _ := prevRaw.object("options"); ok && prevOptions != nil && rawString(prevOptions, "apiKey") != "" {
				apiKey = rawString(prevOptions, "apiKey")
			}
		}
	}
	if apiKey != "" {
		settings.set("apiKey", mustJSON(apiKey))
	}
	obj.set("settings", settings.marshal())

	// 模型目录：整体以界面为准，但每个仍然存在的模型保留它原来的未知字段。
	models := newOrderedObject()
	for i := range p.Models {
		m := &p.Models[i]
		mobj := newOrderedObject()
		if m.raw != nil && m.exists {
			for _, k := range m.raw.keys {
				mobj.set(k, m.raw.vals[k])
			}
		}
		mobj.del("modalities")
		mobj.del("reasoning")
		if _, ok := mobj.vals["modelID"]; !ok {
			mobj.set("modelID", mustJSON(m.ID))
		}
		mobj.set("name", mustJSON(m.Name))
		if m.Context > 0 || m.MaxOutput > 0 {
			limit := newOrderedObject()
			if m.Context > 0 {
				limit.set("context", mustJSON(m.Context))
			}
			if m.MaxOutput > 0 {
				limit.set("output", mustJSON(m.MaxOutput))
			}
			mobj.set("limit", limit.marshal())
		} else {
			mobj.del("limit")
		}

		caps, ok, _ := mobj.object("capabilities")
		if !ok || caps == nil {
			caps = newOrderedObject()
		}
		caps.set("input", mustJSON(normalizeModelInputs(m.Inputs)))
		caps.set("output", mustJSON([]string{"text"}))
		reasoning := newOrderedObject()
		reasoning.set("supported", mustJSON(m.Reasoning))
		caps.set("reasoning", reasoning.marshal())
		mobj.set("capabilities", caps.marshal())

		// 推理档位 → variants：档位名当 id，「API 参数值」放进 settings.reasoningEffort。
		tiers := normalizeTiers(m.Tiers)
		if m.Reasoning && len(tiers) > 0 {
			variants := make([]map[string]interface{}, 0, len(tiers))
			for _, t := range tiers {
				v := map[string]interface{}{"id": t.Level}
				if t.Value != "" {
					v["settings"] = map[string]string{"reasoningEffort": t.Value}
				}
				variants = append(variants, v)
			}
			mobj.set("variants", mustJSON(variants))
		} else {
			mobj.del("variants")
		}

		if cost, ok := buildProviderCost(m.Effective); ok {
			mobj.set("cost", cost)
		} else {
			mobj.del("cost")
		}
		models.set(m.ID, mobj.marshal())
	}
	if len(p.Models) > 0 {
		obj.set("models", models.marshal())
	} else {
		obj.del("models")
	}

	s.providers.set(p.ID, obj.marshal())
	// 老块里的同名项（含改名前的 id）一并清掉：2.0/2.1 会同时读到两块，留着就是重复供应商。
	if s.legacy != nil {
		for _, id := range []string{p.ID, previousID} {
			if id == "" {
				continue
			}
			if _, ok := s.legacy.vals[id]; ok {
				s.legacy.del(id)
				s.legacyDirty = true
			}
		}
	}

	// 价格元数据同步：以本次提交为准，删掉不再存在的模型。
	if len(p.Models) > 0 {
		if s.pricing.Providers == nil {
			s.pricing.Providers = map[string]map[string]providerPricing{}
		}
		modelsPricing := map[string]providerPricing{}
		for i := range p.Models {
			modelsPricing[p.Models[i].ID] = p.Models[i].Pricing.normalized()
		}
		s.pricing.Providers[p.ID] = modelsPricing
	} else {
		delete(s.pricing.Providers, p.ID)
	}
	if previousID != "" && previousID != p.ID {
		delete(s.pricing.Providers, previousID)
	}
	return nil
}

// deleteProvider 从配置与价格文件里删掉一个供应商。
func (s *providerConfigStore) deleteProvider(id string) error {
	found := false
	if _, ok := s.providers.vals[id]; ok {
		s.providers.del(id)
		found = true
	}
	if s.legacy != nil {
		if _, ok := s.legacy.vals[id]; ok {
			s.legacy.del(id)
			s.legacyDirty = true
			found = true
		}
	}
	if !found {
		return fmt.Errorf("找不到该供应商")
	}
	delete(s.pricing.Providers, id)
	return nil
}

// write 把内存里的配置写回磁盘（配置文件 + 价格文件）。
func (s *providerConfigStore) write(pricingPath string) error {
	s.doc.set(providerWriteBlock, s.providers.marshal())
	if s.legacyDirty && s.legacy != nil {
		if len(s.legacy.keys) == 0 {
			// 老块已全部迁走：整键删掉，不留一个空 {} 让配置文件变难读。
			s.doc.del(providerLegacyBlock)
		} else {
			s.doc.set(providerLegacyBlock, s.legacy.marshal())
		}
	}
	data, err := s.doc.marshalIndent()
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, data, 0o644, true); err != nil {
		return err
	}
	if pricingPath != "" {
		s.pricing.Version = providerPricingFileVersion
		pdata, err := json.MarshalIndent(s.pricing, "", "  ")
		if err != nil {
			return err
		}
		pdata = append(pdata, '\n')
		if err := writeFileAtomic(pricingPath, pdata, 0o600, false); err != nil {
			return err
		}
	}
	return nil
}

// writeFileAtomic 原子写文件：同目录临时文件 + rename，避免中途失败留下半个 JSON。
// backup 为真时先把旧内容备份到 <path>.provider-bak（只留一份，救急用）。
func writeFileAtomic(path string, data []byte, perm os.FileMode, backup bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建配置目录失败：%v", err)
	}
	if st, err := os.Stat(path); err == nil {
		perm = st.Mode().Perm()
		if backup {
			if old, rerr := os.ReadFile(path); rerr == nil && len(old) > 0 {
				_ = os.WriteFile(path+".provider-bak", old, 0o600)
			}
		}
	}
	tmp, err := os.CreateTemp(dir, ".opencode-providers-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败：%v", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("写入配置失败：%v", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("写入配置失败：%v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入配置失败：%v", err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("设置配置权限失败：%v", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换配置失败：%v", err)
	}
	return nil
}

// providerStripJSONC 把 opencode 配置（可能是 JSONC）整理成纯 JSON：
// 复用 opencode_ops.go 的 stripJSONC 去注释，再去掉尾随逗号。
// 第二个返回值恒为 true：无论原文件是纯 JSON 还是 JSONC，整理都无害。
func providerStripJSONC(raw []byte) ([]byte, bool) {
	return removeTrailingCommas(stripJSONC(raw)), true
}

// removeTrailingCommas 去掉 `,]` / `,}`（跳过字符串内容）。
func removeTrailingCommas(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inString, escaped := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\n' || raw[j] == '\r') {
				j++
			}
			if j < len(raw) && (raw[j] == ']' || raw[j] == '}') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// ---------- 解析 ----------

// parseProviderEntry 把一个供应商的原始对象解析成界面条目。
func parseProviderEntry(id string, obj *orderedObject, isV2 bool) *providerEntry {
	entry := &providerEntry{ID: id, raw: obj, Protocol: "custom", Models: []providerModel{}}
	if name := rawString(obj, "name"); name != "" {
		entry.Name = name
	} else {
		entry.Name = id
	}
	pkgField, settingsField := "npm", "options"
	if isV2 {
		pkgField, settingsField = "package", "settings"
	}
	entry.Package = rawString(obj, pkgField)
	entry.Protocol = protocolFromPackage(entry.Package)
	if settings, ok, _ := obj.object(settingsField); ok && settings != nil {
		entry.BaseURL = rawString(settings, "baseURL")
		if key := rawString(settings, "apiKey"); key != "" {
			entry.APIKey = maskProviderKey(key)
			entry.APIKeySet = true
		}
	}
	if models, ok, _ := obj.object("models"); ok && models != nil {
		for _, mid := range models.keys {
			mobj, err := parseOrderedObject(models.vals[mid])
			if err != nil {
				logWarn("[providers] skip unparsable model %q of %q: %v", mid, id, err)
				continue
			}
			entry.Models = append(entry.Models, parseProviderModel(mid, mobj, isV2))
		}
	}
	return entry
}

// parseProviderModel 解析一个模型条目（两代字段差异都在这里抹平）。
func parseProviderModel(id string, obj *orderedObject, isV2 bool) providerModel {
	model := providerModel{ID: id, raw: obj, exists: true, Inputs: []string{"text"}, Tiers: []providerReasoningTier{}}
	model.Name = rawString(obj, "name")
	if model.Name == "" {
		model.Name = id
	}
	if limit, ok, _ := obj.object("limit"); ok && limit != nil {
		model.Context = rawInt64(limit, "context")
		model.MaxOutput = rawInt64(limit, "output")
	}
	inputsRaw := []string(nil)
	if isV2 {
		if caps, ok, _ := obj.object("capabilities"); ok && caps != nil {
			inputsRaw = rawStrings(caps, "input")
			if r, ok, _ := caps.object("reasoning"); ok && r != nil {
				model.Reasoning = rawBool(r, "supported")
				if model.Reasoning {
					model.Tiers = tiersFromEffort(rawStrings(r, "effort"))
				}
			}
		}
		if tiers, ok := tiersFromVariants(obj); ok && len(tiers) > 0 {
			model.Tiers = tiers
		}
	} else {
		if mods, ok, _ := obj.object("modalities"); ok && mods != nil {
			inputsRaw = rawStrings(mods, "input")
		}
		model.Reasoning = rawBool(obj, "reasoning")
	}
	if len(inputsRaw) > 0 {
		model.Inputs = normalizeModelInputs(inputsRaw)
	}
	model.Pricing = providerPricing{Currency: "USD", Rate: providerPricingDefaultRate, Multiplier: 1}
	if cost, ok, _ := obj.object("cost"); ok && cost != nil {
		model.Pricing.Input = rawFloat(cost, "input")
		model.Pricing.Output = rawFloat(cost, "output")
		if cache, ok, _ := cost.object("cache"); ok && cache != nil {
			model.Pricing.CacheRead = rawFloat(cache, "read")
			model.Pricing.CacheWrite = rawFloat(cache, "write")
		} else {
			model.Pricing.CacheRead = rawFloat(cost, "cache_read")
			model.Pricing.CacheWrite = rawFloat(cost, "cache_write")
		}
	} else if raw, ok := obj.vals["cost"]; ok {
		// cost 也允许数组（分档计价）：界面只看第一档，保存时按普通对象回写。
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 {
			if first, err := parseOrderedObject(arr[0]); err == nil {
				model.Pricing.Input = rawFloat(first, "input")
				model.Pricing.Output = rawFloat(first, "output")
				if cache, ok, _ := first.object("cache"); ok && cache != nil {
					model.Pricing.CacheRead = rawFloat(cache, "read")
					model.Pricing.CacheWrite = rawFloat(cache, "write")
				}
			}
		}
	}
	model.Effective = model.Pricing.normalized()
	return model
}

// tiersFromVariants 从 variants 数组还原「档位 → API 参数值」。
func tiersFromVariants(obj *orderedObject) ([]providerReasoningTier, bool) {
	raw, ok := obj.vals["variants"]
	if !ok {
		return nil, false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, false
	}
	out := make([]providerReasoningTier, 0, len(arr))
	for _, item := range arr {
		vobj, err := parseOrderedObject(item)
		if err != nil {
			continue
		}
		level := rawString(vobj, "id")
		if level == "" {
			continue
		}
		out = append(out, providerReasoningTier{Level: level, Value: variantValue(vobj)})
	}
	return out, true
}

// variantValue 取 variant 里最像「API 参数值」的那个字符串。
func variantValue(vobj *orderedObject) string {
	for _, field := range []string{"settings", "body"} {
		sub, ok, _ := vobj.object(field)
		if !ok || sub == nil {
			continue
		}
		for _, key := range []string{"reasoningEffort", "reasoning_effort", "effort", "reasoning"} {
			if v := rawString(sub, key); v != "" {
				return v
			}
		}
	}
	return ""
}

// tiersFromEffort 把只有档位名（capabilities.reasoning.effort）的写法补成「档位 = 参数值」。
func tiersFromEffort(efforts []string) []providerReasoningTier {
	levels := normalizeTiersLevels(efforts)
	out := make([]providerReasoningTier, 0, len(levels))
	for _, level := range levels {
		out = append(out, providerReasoningTier{Level: level, Value: level})
	}
	return out
}

// applyPricing 用价格文件里的基础价覆盖从配置读到的价格。
func applyPricing(models *[]providerModel, pricing map[string]providerPricing) {
	if len(pricing) == 0 || models == nil {
		return
	}
	for i := range *models {
		p, ok := pricing[(*models)[i].ID]
		if !ok {
			continue
		}
		(*models)[i].Pricing = p.normalized()
		(*models)[i].Effective = (*models)[i].Pricing.effectiveUSD()
	}
}

// normalize 补默认值：币种默认 USD、倍率默认 1、汇率默认 7.2。
func (p providerPricing) normalized() providerPricing {
	out := p
	out.Currency = strings.ToUpper(strings.TrimSpace(out.Currency))
	if out.Currency != "CNY" {
		out.Currency = "USD"
	}
	if out.Rate <= 0 {
		out.Rate = providerPricingDefaultRate
	}
	if out.Multiplier < 0 {
		out.Multiplier = 0
	}
	if out.Multiplier == 0 {
		out.Multiplier = 1
	}
	return out
}

// effectiveUSD 折算成 opencode 认识的 USD / 每百万 token：基础价 × 倍率 ÷ 汇率（人民币时）。
func (p providerPricing) effectiveUSD() providerPricing {
	n := p.normalized()
	factor := n.Multiplier
	if n.Currency == "CNY" {
		factor = factor / n.Rate
	}
	return providerPricing{
		Currency:   "USD",
		Rate:       providerPricingDefaultRate,
		Multiplier: 1,
		Input:      roundProviderPrice(n.Input * factor),
		CacheRead:  roundProviderPrice(n.CacheRead * factor),
		CacheWrite: roundProviderPrice(n.CacheWrite * factor),
		Output:     roundProviderPrice(n.Output * factor),
	}
}

// buildProviderCost 生成写进配置的 cost 对象；全为 0 时返回 false（不带价格）。
func buildProviderCost(p providerPricing) ([]byte, bool) {
	if p.Input == 0 && p.Output == 0 && p.CacheRead == 0 && p.CacheWrite == 0 {
		return nil, false
	}
	cost := newOrderedObject()
	cost.set("input", mustJSON(roundProviderPrice(p.Input)))
	cost.set("output", mustJSON(roundProviderPrice(p.Output)))
	if p.CacheRead != 0 || p.CacheWrite != 0 {
		cache := newOrderedObject()
		cache.set("read", mustJSON(roundProviderPrice(p.CacheRead)))
		cache.set("write", mustJSON(roundProviderPrice(p.CacheWrite)))
		cost.set("cache", cache.marshal())
	}
	return cost.marshal(), true
}

// roundProviderPrice 把价格收敛到 6 位小数：避免 JSON 里出现 0.30000000000000004。
func roundProviderPrice(v float64) float64 {
	if v < 0 {
		v = 0
	}
	scaled := v * 1e6
	if scaled > 1e15 {
		return v
	}
	return float64(int64(scaled+0.5)) / 1e6
}

// protocolFromPackage 从运行时包名反推协议；认不出来时返回 custom。
func protocolFromPackage(pkg string) string {
	p := strings.TrimPrefix(strings.TrimSpace(pkg), "aisdk:")
	switch {
	case strings.Contains(p, "openai-compatible/responses"), strings.HasSuffix(p, "openai/responses"):
		return "openai-responses"
	case strings.Contains(p, "openai-compatible"):
		return "openai-chat"
	case strings.Contains(p, "anthropic"):
		return "anthropic"
	case strings.Contains(p, "google"), strings.Contains(p, "gemini"):
		return "gemini"
	case strings.Contains(p, "openai"):
		return "openai-responses"
	}
	return "custom"
}

// providerPackageFor 按风格与协议给出包名；custom 协议保留用户原来的包名。
func providerPackageFor(protocol, style, fallback string) string {
	if pkg, ok := providerPackages[style][protocol]; ok {
		return pkg
	}
	return fallback
}

// styleFromPackage 判断一个包名属于哪一代。
func styleFromPackage(pkg string) string {
	pkg = strings.TrimSpace(pkg)
	switch {
	case strings.HasPrefix(pkg, "@opencode/ai/providers/"):
		return providerStyleNative
	case strings.HasPrefix(pkg, "aisdk:"):
		return providerStyleAISDK
	}
	return ""
}

// maskProviderKey 只保留首尾各几位，中间打码。
func maskProviderKey(key string) string {
	if len(key) <= 8 {
		return "••••"
	}
	return key[:3] + "••••" + key[len(key)-4:]
}

// ---------- 版本 / 运行期探测 ----------

// providerPackageStyle 决定保存时用哪一代包名（详见文件头的实测矩阵）。
func (m *AdminMux) providerPackageStyle(store *providerConfigStore) string {
	if s := m.detectStyleFromOpencode(); s != "" {
		return s
	}
	if m.opencode != nil {
		if v := m.opencode.selectedOpencodeVersion(); v != "" {
			if s := styleFromVersion(v); s != "" {
				return s
			}
		}
	}
	if store != nil {
		for _, e := range store.entries {
			if s := styleFromPackage(e.Package); s != "" {
				return s
			}
		}
	}
	return providerStyleNative
}

// styleFromVersion：2.2.0 起支持新包名（2.0/2.1 只认 aisdk）。
func styleFromVersion(version string) string {
	ver, ok := parseSemVersion(strings.TrimPrefix(strings.TrimSpace(version), "v"))
	if !ok {
		return ""
	}
	base, ok := parseSemVersion("2.2.0")
	if !ok {
		return ""
	}
	if compareSemVersion(ver, base) >= 0 {
		return providerStyleNative
	}
	return providerStyleAISDK
}

// detectStyleFromOpencode 问一次运行中的 opencode：它内置 provider 用的是哪代包名。
// opencode 没跑、拿不到凭据、超时都返回空串（交给版本号兜底）。
func (m *AdminMux) detectStyleFromOpencode() string {
	if m.opencode == nil || !m.opencode.Running() {
		return ""
	}
	req, err := http.NewRequest(http.MethodGet, m.ocAPIBase()+"/api/provider", nil)
	if err != nil {
		return ""
	}
	if pw := m.opencode.Token(); pw != "" {
		req.SetBasicAuth("opencode", pw)
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ""
	}
	var payload struct {
		Data []struct {
			Package string `json:"package"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	for _, p := range payload.Data {
		if s := styleFromPackage(p.Package); s != "" {
			return s
		}
	}
	return ""
}

// ---------- 运行期合并（别处添加的供应商 / 模型） ----------

// providerRuntimeEntry 是运行中 opencode `GET /api/provider` 返回的一条供应商，
// 只保留与界面相关的字段（内置条目字段很多，多余的原样忽略）。
//
// 2.4.x 的 /api/provider **只给供应商，不给模型**（模型在 /api/model，见
// providerRuntimeModel）；Models 字段是更早版本的口径，保留兼容。
type providerRuntimeEntry struct {
	ID            string `json:"id"`
	IntegrationID string `json:"integrationID"`
	Name          string `json:"name"`
	Source        string `json:"source"`
	Package       string `json:"package"`
	Activation    string `json:"activation"`
	Env           struct {
		APIKey string `json:"apiKey"`
	} `json:"env"`
	Options struct {
		APIKey  string `json:"apiKey"`
		BaseURL string `json:"baseURL"`
	} `json:"options"`
	// Settings 是 2.4.x 的写法：密钥与地址都在这里（不是 env/options）。
	Settings struct {
		APIKey  string `json:"apiKey"`
		BaseURL string `json:"baseURL"`
	} `json:"settings"`
	Models []struct {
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
	} `json:"models"`
}

// providerRuntimeModel 是运行中 opencode `GET /api/model` 返回的一条模型。
//
// 这个接口才是「别处添加的模型」的真正来源：它汇总了配置文件、`opencode auth login`、
// 环境变量与内置供应商最终加载出来的全部模型（2.4.x 的 /api/provider 只有供应商）。
// cost 在该接口里是**数组**（tiered pricing，按 token 量分层），这里只取第一档；
// 更早版本可能是单个对象，两种都认。
type providerRuntimeModel struct {
	ID         string `json:"id"`
	ModelID    string `json:"modelID"`
	ProviderID string `json:"providerID"`
	Name       string `json:"name"`
	Enabled    *bool  `json:"enabled"`
	// Compatibility 里的 reasoningField 表示该模型通过哪个字段回推理内容，
	// 非空即说明是推理模型（2.4.x 的 capabilities 里没有 reasoning 字段）。
	Compatibility struct {
		ReasoningField string `json:"reasoningField"`
	} `json:"compatibility"`
	Capabilities struct {
		Input      []string `json:"input"`
		Reasoning  bool     `json:"reasoning"`
		Attachment bool     `json:"attachment"`
	} `json:"capabilities"`
	// Variants 是推理档位（low / high / ...），settings.reasoningEffort 是发给 API 的值。
	Variants []struct {
		ID       string `json:"id"`
		Settings struct {
			ReasoningEffort string `json:"reasoningEffort"`
		} `json:"settings"`
	} `json:"variants"`
	Limit struct {
		Context int64 `json:"context"`
		Output  int64 `json:"output"`
	} `json:"limit"`
	Cost json.RawMessage `json:"cost"`
}

// providerRuntimeCost 是 /api/model 里 cost 的一档（USD / 每百万 token）。
type providerRuntimeCost struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
	Cache  struct {
		Read  float64 `json:"read"`
		Write float64 `json:"write"`
	} `json:"cache"`
}

// parseRuntimeCost 解析 cost：2.4.x 是数组（取第一档），旧版本可能是单个对象。
func parseRuntimeCost(raw json.RawMessage) providerRuntimeCost {
	if len(raw) == 0 {
		return providerRuntimeCost{}
	}
	var tiers []providerRuntimeCost
	if err := json.Unmarshal(raw, &tiers); err == nil {
		if len(tiers) > 0 {
			return tiers[0]
		}
		return providerRuntimeCost{}
	}
	var one providerRuntimeCost
	_ = json.Unmarshal(raw, &one)
	return one
}

// fetchRuntimeProviders 读运行中 opencode 实际加载的供应商列表。
// 它包含：配置文件里的供应商、`opencode auth login` 写进凭据文件的供应商、
// 环境变量注入的供应商（ANTHROPIC_API_KEY 等），以及 opencode 内置的供应商。
// 未运行 / 未就绪 / 接口不认时返回 nil（界面就只剩配置文件里的那些，与旧行为一致）。
func (m *AdminMux) fetchRuntimeProviders() []providerRuntimeEntry {
	if m.opencode == nil || !m.opencode.Running() {
		return nil
	}
	resp, err := m.ocAPICall(http.MethodGet, "/api/provider", nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil
	}
	var payload struct {
		Data []providerRuntimeEntry `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		// 有的版本直接返回数组：两种都认，免得整个功能静默失效。
		var arr []providerRuntimeEntry
		if err := json.Unmarshal(body, &arr); err != nil {
			return nil
		}
		payload.Data = arr
	}
	return payload.Data
}

// fetchRuntimeModels 读运行中 opencode 实际加载的模型列表（GET /api/model）。
//
// 它与 /api/provider 是两条线：/api/provider 只给供应商与包名（2.4.x 起不再带
// models），模型全靠这个接口。来源包括配置文件、`opencode auth login`、环境变量与
// 内置供应商 —— 也就是用户说的「通过其他方式添加的模型」。
// 未运行 / 旧版本没有该接口时返回 nil，合并逻辑自动退回只读供应商。
func (m *AdminMux) fetchRuntimeModels() []providerRuntimeModel {
	if m.opencode == nil || !m.opencode.Running() {
		return nil
	}
	resp, err := m.ocAPICall(http.MethodGet, "/api/model", nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil
	}
	var payload struct {
		Data []providerRuntimeModel `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		var arr []providerRuntimeModel
		if err := json.Unmarshal(body, &arr); err != nil {
			return nil
		}
		payload.Data = arr
	}
	return payload.Data
}

// mergeRuntimeProviders 把运行中的供应商并进快照（只读用途：GET /api/providers）。
//
//   - 配置文件里没有的供应商：作为 runtime-only 条目补进列表（可看、可查看模型，
//     但界面上不能编辑/删除 —— 它的出处不在这个配置文件里）；
//   - 配置文件里有、模型比运行期少的：把运行期多出来的模型补进来（标记 FromRuntime），
//     只用来展示，不参与保存；
//   - 配置文件里有、只是暂时被停用/未加载的：不动它。
func mergeRuntimeProviders(store *providerConfigStore, runtime []providerRuntimeEntry, models []providerRuntimeModel) {
	if store == nil {
		return
	}
	// /api/model 按 providerID 分组：先跟着 /api/provider 走，再把「供应商列表里没有、
	// 但模型指向配置文件里已有供应商」的条目补进去（接口可能截断，别把模型丢了）。
	byProvider := make(map[string][]providerRuntimeModel, len(runtime))
	for _, m := range models {
		pid := strings.TrimSpace(m.ProviderID)
		if pid == "" {
			continue
		}
		byProvider[pid] = append(byProvider[pid], m)
	}
	for _, rt := range runtime {
		rt.ID = strings.TrimSpace(rt.ID)
		if rt.ID == "" || !providerIDRe.MatchString(rt.ID) {
			continue
		}
		builtin := providerRuntimeIsBuiltin(rt)
		baseURL := firstNonEmpty(strings.TrimSpace(rt.Settings.BaseURL), strings.TrimSpace(rt.Options.BaseURL))
		if existing := store.find(rt.ID); existing != nil {
			mergeRuntimeEntryModels(existing, rt)
			mergeRuntimeModelList(existing, byProvider[rt.ID])
			delete(byProvider, rt.ID)
			if existing.BaseURL == "" && baseURL != "" {
				existing.BaseURL = baseURL
			}
			continue
		}
		if len(store.entries) >= providerMaxProviders {
			continue
		}
		entry := &providerEntry{
			ID:       rt.ID,
			Name:     firstNonEmpty(strings.TrimSpace(rt.Name), rt.ID),
			Protocol: protocolFromPackage(rt.Package),
			Package:  strings.TrimSpace(rt.Package),
			BaseURL:  baseURL,
			Models:   []providerModel{},
			Source:   "runtime-only",
			Builtin:  builtin,
		}
		if entry.Protocol == "" {
			entry.Protocol = "custom"
		}
		entry.APIKeySet = runtimeEntryHasKey(rt)
		mergeRuntimeEntryModels(entry, rt)
		mergeRuntimeModelList(entry, byProvider[rt.ID])
		delete(byProvider, rt.ID)
		store.entries = append(store.entries, entry)
	}
	for pid, list := range byProvider {
		if entry := store.find(pid); entry != nil {
			mergeRuntimeModelList(entry, list)
		}
	}
}

// runtimeEntryHasKey 判断运行期供应商是否带了密钥（2.4.x 在 settings，旧版在 env/options）。
func runtimeEntryHasKey(rt providerRuntimeEntry) bool {
	return strings.TrimSpace(rt.Settings.APIKey) != "" ||
		strings.TrimSpace(rt.Env.APIKey) != "" ||
		strings.TrimSpace(rt.Options.APIKey) != ""
}

// providerRuntimeIsBuiltin 判断 /api/provider 的条目是不是 opencode 内置供应商。
// 2.4.x 没有 source 字段，但有 integrationID（内置渠道才会填）；老版本给的是
// "built-in" / "builtin"，大小写与连字符都不稳定，统一归一化后比较。
func providerRuntimeIsBuiltin(rt providerRuntimeEntry) bool {
	if strings.TrimSpace(rt.IntegrationID) != "" {
		return true
	}
	s := strings.ToLower(strings.TrimSpace(rt.Source))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s == "builtin"
}

// mergeRuntimeEntryModels 合并老版本 /api/provider 自带的 models 字段。
func mergeRuntimeEntryModels(entry *providerEntry, rt providerRuntimeEntry) {
	known := make(map[string]bool, len(entry.Models))
	for _, m := range entry.Models {
		known[m.ID] = true
	}
	for _, m := range rt.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" || known[id] {
			continue
		}
		known[id] = true
		model := providerModel{
			ID:        id,
			Name:      firstNonEmpty(strings.TrimSpace(m.Name), id),
			Inputs:    []string{"text"},
			Reasoning: m.Reasoning,
			Tiers:     []providerReasoningTier{},
			Pricing: providerPricing{
				Currency:   "USD",
				Rate:       providerPricingDefaultRate,
				Multiplier: 1,
				Input:      m.Cost.Input,
				Output:     m.Cost.Output,
				CacheRead:  m.Cost.CacheRead,
				CacheWrite: m.Cost.CacheWrite,
			},
			FromRuntime: true,
		}
		if m.Attachment {
			model.Inputs = []string{"text", "image"}
		}
		if model.Reasoning {
			model.Tiers = tiersFromEffort([]string{"low", "medium", "high"})
		}
		model.Effective = model.Pricing.normalized()
		entry.Models = append(entry.Models, model)
	}
}

// mergeRuntimeModelList 把 /api/model 返回、界面快照里还没有的模型补进条目（只看不存）。
// 配置文件里已有的模型 id 一律跳过：配置优先，运行期只负责补缺。
func mergeRuntimeModelList(entry *providerEntry, models []providerRuntimeModel) {
	known := make(map[string]bool, len(entry.Models))
	for _, m := range entry.Models {
		known[m.ID] = true
	}
	for _, m := range models {
		id := strings.TrimSpace(firstNonEmpty(m.ID, m.ModelID))
		if id == "" || known[id] {
			continue
		}
		known[id] = true
		inputs := normalizeRuntimeInputs(m.Capabilities.Input)
		cost := parseRuntimeCost(m.Cost)
		reasoning := m.Capabilities.Reasoning ||
			strings.TrimSpace(m.Compatibility.ReasoningField) != "" ||
			len(m.Variants) > 0
		model := providerModel{
			ID:        id,
			Name:      firstNonEmpty(strings.TrimSpace(m.Name), id),
			Context:   m.Limit.Context,
			MaxOutput: m.Limit.Output,
			Inputs:    inputs,
			Reasoning: reasoning,
			Tiers:     runtimeModelTiers(m.Variants),
			Pricing: providerPricing{
				Currency:   "USD",
				Rate:       providerPricingDefaultRate,
				Multiplier: 1,
				Input:      cost.Input,
				Output:     cost.Output,
				CacheRead:  cost.Cache.Read,
				CacheWrite: cost.Cache.Write,
			},
			FromRuntime: true,
		}
		model.Effective = model.Pricing.normalized()
		entry.Models = append(entry.Models, model)
	}
}

// normalizeRuntimeInputs 把 /api/model 的 capabilities.input 收敛成界面认识的
// text / image 两类（video / audio / pdf 属于 opencode 的扩展模态，界面先不展示）。
func normalizeRuntimeInputs(in []string) []string {
	out := []string{"text"}
	for _, v := range in {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "image":
			out = append(out, "image")
		}
	}
	return out
}

// runtimeModelTiers 把 /api/model 的 variants（low/medium/high…）转成档位表，
// 值优先取 settings.reasoningEffort，缺省用 variant id。
func runtimeModelTiers(variants []struct {
	ID       string `json:"id"`
	Settings struct {
		ReasoningEffort string `json:"reasoningEffort"`
	} `json:"settings"`
}) []providerReasoningTier {
	out := make([]providerReasoningTier, 0, len(variants))
	for _, v := range variants {
		level := strings.TrimSpace(v.ID)
		if level == "" {
			continue
		}
		value := strings.TrimSpace(v.Settings.ReasoningEffort)
		if value == "" {
			value = level
		}
		out = append(out, providerReasoningTier{Level: level, Value: value})
	}
	return normalizeTiers(out)
}

// ---------- 校验 ----------

// validateProviderEntry 校验并规整一次保存请求。返回的 error 文案直接给界面显示。
func validateProviderEntry(p *providerEntry) error {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.BaseURL = strings.TrimSpace(p.BaseURL)
	p.Protocol = strings.TrimSpace(p.Protocol)
	p.APIKey = strings.TrimSpace(p.APIKey)
	p.Package = strings.TrimSpace(p.Package)

	if !providerIDRe.MatchString(p.ID) {
		return fmt.Errorf("Provider ID 不能包含空格、斜杠、井号或引号（最长 64 字符）")
	}
	if p.Name == "" {
		p.Name = p.ID
	}
	if len(p.Name) > 120 {
		return fmt.Errorf("显示名称过长（最多 120 字）")
	}
	if p.Protocol == "" || p.Protocol == "custom" {
		// 手写配置里的其它适配器：协议认不出来，但允许原样保留，只改名称/地址/模型。
		p.Protocol = "custom"
		if !providerPackageRe.MatchString(p.Package) {
			return fmt.Errorf("请选择 API 协议")
		}
	} else if _, ok := providerPackages[providerStyleNative][p.Protocol]; !ok {
		return fmt.Errorf("不支持的 API 协议：%s", p.Protocol)
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("API 地址需为合法的 http(s) 地址")
	}
	if len(p.BaseURL) > 2048 {
		return fmt.Errorf("API 地址过长")
	}
	if p.APIKey != "" && !strings.Contains(p.APIKey, "••") && len(p.APIKey) > 4096 {
		return fmt.Errorf("API 密钥过长")
	}
	if len(p.Models) > providerMaxModels {
		return fmt.Errorf("模型数量超过上限（%d）", providerMaxModels)
	}
	seen := map[string]bool{}
	for i := range p.Models {
		m := &p.Models[i]
		m.ID = strings.TrimSpace(m.ID)
		m.Name = strings.TrimSpace(m.Name)
		if !providerModelIDRe.MatchString(m.ID) {
			return fmt.Errorf("模型 ID 不合法：%s", m.ID)
		}
		if seen[m.ID] {
			return fmt.Errorf("模型 ID 重复：%s", m.ID)
		}
		seen[m.ID] = true
		if m.Name == "" {
			m.Name = m.ID
		}
		if m.Context < 0 || m.MaxOutput < 0 {
			return fmt.Errorf("模型 %s 的上下文/输出上限不能为负数", m.ID)
		}
		if m.Context > 100_000_000 || m.MaxOutput > 100_000_000 {
			return fmt.Errorf("模型 %s 的上下文/输出上限过大", m.ID)
		}
		m.Inputs = normalizeModelInputs(m.Inputs)
		m.Tiers = normalizeTiers(m.Tiers)
		if m.Reasoning && len(m.Tiers) == 0 {
			// 开了推理却没填档位：给一组与 opencode 默认一致的档位，避免「开关打开但没效果」。
			m.Tiers = tiersFromEffort([]string{"low", "medium", "high"})
		}
		if err := validatePricing(m.Pricing); err != nil {
			return fmt.Errorf("模型 %s：%v", m.ID, err)
		}
		m.Pricing = m.Pricing.normalized()
		m.Effective = m.Pricing.effectiveUSD()
	}
	return nil
}

// validatePricing 校验价格字段的取值范围。
func validatePricing(p providerPricing) error {
	values := []struct {
		name string
		v    float64
	}{
		{"输入价格", p.Input}, {"输出价格", p.Output},
		{"缓存读取价格", p.CacheRead}, {"缓存写入价格", p.CacheWrite},
	}
	for _, item := range values {
		if item.v < 0 || item.v > 1e6 {
			return fmt.Errorf("%s超出范围", item.name)
		}
	}
	if p.Multiplier < 0 || p.Multiplier > 1000 {
		return fmt.Errorf("倍率超出范围（0-1000）")
	}
	if p.Rate != 0 && (p.Rate < 0.01 || p.Rate > 1000) {
		return fmt.Errorf("汇率超出范围（0.01-1000）")
	}
	return nil
}

// normalizeModelInputs 只保留 opencode 认识的输入模态，且始终包含 text。
func normalizeModelInputs(in []string) []string {
	hasText, hasImage := false, false
	for _, v := range in {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "text":
			hasText = true
		case "image":
			hasImage = true
		}
	}
	out := []string{}
	if hasText || !hasImage {
		out = append(out, "text")
	}
	if hasImage {
		out = append(out, "image")
	}
	return out
}

// normalizeTiersLevels 去重、校验、限长，保持界面顺序。
func normalizeTiersLevels(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || !providerTierRe.MatchString(v) || seen[strings.ToLower(v)] {
			continue
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
		if len(out) >= providerMaxTiers {
			break
		}
	}
	return out
}

// normalizeTiers 规整「档位 + API 参数值」列表。
func normalizeTiers(in []providerReasoningTier) []providerReasoningTier {
	out := []providerReasoningTier{}
	seen := map[string]bool{}
	for _, t := range in {
		level := strings.TrimSpace(t.Level)
		if level == "" || !providerTierRe.MatchString(level) {
			continue
		}
		if seen[strings.ToLower(level)] {
			continue
		}
		value := strings.TrimSpace(t.Value)
		if len(value) > 120 {
			value = value[:120]
		}
		seen[strings.ToLower(level)] = true
		out = append(out, providerReasoningTier{Level: level, Value: value})
		if len(out) >= providerMaxTiers {
			break
		}
	}
	return out
}

// ---------- 小工具 ----------

func mustJSON(v interface{}) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

func rawString(o *orderedObject, key string) string {
	raw, ok := o.vals[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func rawInt64(o *orderedObject, key string) int64 {
	raw, ok := o.vals[key]
	if !ok {
		return 0
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return 0
		}
		return int64(f)
	}
	return n
}

func rawFloat(o *orderedObject, key string) float64 {
	raw, ok := o.vals[key]
	if !ok {
		return 0
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0
	}
	return f
}

func rawBool(o *orderedObject, key string) bool {
	raw, ok := o.vals[key]
	if !ok {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false
	}
	return b
}

func rawStrings(o *orderedObject, key string) []string {
	raw, ok := o.vals[key]
	if !ok {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// del 删除一个键（有序对象：键列表与值表同时清理）。
func (o *orderedObject) del(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

// ---------- HTTP 接口 ----------

// handleProviders 返回当前供应商列表（密钥掩码）与是否需要重启。
func (m *AdminMux) handleProviders(w http.ResponseWriter, r *http.Request) {
	providerWriteMu.Lock()
	defer providerWriteMu.Unlock()
	store, err := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
	if err != nil {
		writeProviderConfigError(w, err)
		return
	}
	store.style = m.providerPackageStyle(store)
	// 运行中的 opencode 比配置文件知道得更多：`opencode auth login` 加的供应商、
	// 环境变量注入的供应商、内置供应商，以及别的工具写进配置后还没重启的模型。
	// 这些一并展示出来，用户才不会以为「别处加的没被读到」。
	mergeRuntimeProviders(store, m.fetchRuntimeProviders(), m.fetchRuntimeModels())
	writeJSON(w, m.providersPayload(store))
}

// providersPayload 组装响应（含运行状态与「改了还没重启」判定）。
func (m *AdminMux) providersPayload(store *providerConfigStore) providersPayload {
	payload := providersPayload{
		OK:        true,
		Path:      store.path,
		Format:    providerWriteBlock,
		Style:     store.style,
		Providers: store.entries,
	}
	if payload.Providers == nil {
		payload.Providers = []*providerEntry{}
	}
	if m.opencode != nil {
		payload.Running = m.opencode.Running()
		payload.RestartRequired = m.providerRestartRequired()
	}
	return payload
}

// providerRestartMarkerName 是「控制台刚改过供应商、等待 OpenCode 重启」的标记文件。
//
// 不再用 opencode.json 的 mtime 判断：用户用别的工具直接改配置时，OpenCode 往往已经
// 自己加载/热更新了新模型，控制台再提示「重启后生效」就是误报。只有控制台自己的保存/
// 删除动作才写这个标记；OpenCode 在标记之后启动过，就说明配置已经被它读到，提示消失。
const providerRestartMarkerName = "provider-restart-pending"

// markProviderRestartPending 记录一次控制台发起的供应商配置变更。
func (m *AdminMux) markProviderRestartPending() {
	if m.renv == nil || strings.TrimSpace(m.renv.DataDir) == "" {
		return
	}
	path := filepath.Join(m.renv.DataDir, providerRestartMarkerName)
	_ = os.WriteFile(path, []byte(time.Now().Format(time.RFC3339Nano)), 0o600)
}

// providerRestartRequired 判断是否有「控制台改过、OpenCode 还没重启」的变更。
func (m *AdminMux) providerRestartRequired() bool {
	if m.opencode == nil || !m.opencode.Running() || m.renv == nil {
		return false
	}
	st, err := os.Stat(filepath.Join(m.renv.DataDir, providerRestartMarkerName))
	if err != nil {
		return false
	}
	pid := m.opencode.effectivePID()
	up, ok := m.opencode.UptimeSeconds(pid)
	if !ok {
		return false
	}
	started := time.Now().Add(-time.Duration(up) * time.Second)
	return st.ModTime().After(started.Add(2 * time.Second))
}

// handleProviderSave 新建 / 修改供应商。{provider, previousId}
func (m *AdminMux) handleProviderSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PreviousID string         `json:"previousId"`
		Provider   *providerEntry `json:"provider"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if req.Provider == nil {
		writeErr(w, "缺少供应商数据", http.StatusBadRequest)
		return
	}
	entry := req.Provider
	if err := validateProviderEntry(entry); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}

	providerWriteMu.Lock()
	defer providerWriteMu.Unlock()
	store, err := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
	if err != nil {
		writeProviderConfigError(w, err)
		return
	}
	store.style = m.providerPackageStyle(store)
	entry.Package = providerPackageFor(entry.Protocol, store.style, entry.Package)

	previousID := strings.TrimSpace(req.PreviousID)
	// 改名时不能把一个存在但不在文件里的条目（运行期补进来的）当成「新条目」覆盖掉，
	// 否则会悄悄生成一份与内置/认证供应商同名的配置。下面统一按 store.fileIDs 判断。
	if existing := store.find(entry.ID); existing != nil && entry.ID != previousID {
		if !store.fileIDs[entry.ID] {
			writeErr(w, fmt.Sprintf("「%s」由 OpenCode 或其它方式提供（不在配置文件里），不能改名；请另建一个新的 Provider ID", entry.ID), http.StatusConflict)
			return
		}
		writeErr(w, fmt.Sprintf("Provider ID 已存在：%s", entry.ID), http.StatusConflict)
		return
	}
	// 内置供应商（source=built-in）：它有 opencode 自带的适配器与鉴权，写一份同 id 的
	// 配置会让它变成「openai 兼容」的自定义供应商，通常都是误操作。改名也拦。
	if entry.Builtin && entry.ID != previousID {
		writeErr(w, fmt.Sprintf("「%s」是 OpenCode 内置供应商，请另建一个新的 Provider ID", entry.ID), http.StatusConflict)
		return
	}
	// 运行期补进来的条目（source=runtime-only）：模型也是运行期看到的，没有配置里的原始字段，
	// 保存时按提交内容整体写进配置 —— 这等于「把别处添加的供应商/模型吸收到配置文件」，
	// 之后它就能在界面里正常编辑了。
	if entry.Source == "runtime-only" {
		for i := range entry.Models {
			entry.Models[i].raw = nil
			entry.Models[i].exists = false
		}
	}
	// 运行期补进来的模型（FromRuntime）如果用户没改过推理开关，就不要把它写进配置：
	// 运行期只给得出「支持推理」，给不出档位（那些是 opencode 内置默认）。
	for i := range entry.Models {
		m := &entry.Models[i]
		if !m.FromRuntime || !m.Reasoning {
			continue
		}
		if len(m.Tiers) == 3 && m.Tiers[0].Level == "low" && m.Tiers[1].Level == "medium" && m.Tiers[2].Level == "high" {
			m.Reasoning = false
		}
	}
	// 密钥沿用已下沉到 store.saveProvider：留空 / 回传掩码即保持原密钥。
	// 沿用原模型的未知字段（family / release_date / options 等）：按 id 从旧条目里接上。
	if prev := store.find(previousID); prev != nil {
		for i := range entry.Models {
			for j := range prev.Models {
				if prev.Models[j].ID == entry.Models[i].ID {
					entry.Models[i].raw = prev.Models[j].raw
					entry.Models[i].exists = prev.Models[j].exists
					break
				}
			}
		}
	}
	if err := store.saveProvider(entry, previousID); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := store.write(m.providerPricingPath()); err != nil {
		writeErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logInfo("[providers] saved %s (%d models, style=%s)", entry.ID, len(entry.Models), store.style)
	m.markProviderRestartPending()
	// 写完重新读一遍再回快照：响应里的条目就是磁盘上的样子（也顺带验证写出的 JSON 可解析）。
	if reloaded, rerr := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath()); rerr == nil {
		reloaded.style = store.style
		store = reloaded
	}
	payload := m.providersPayload(store)
	if payload.Running {
		payload.RestartRequired = true
	}
	writeJSON(w, payload)
}

// handleProviderDelete 删除供应商。{id}
func (m *AdminMux) handleProviderDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	id := strings.TrimSpace(req.ID)
	if !providerIDRe.MatchString(id) {
		writeErr(w, "供应商 ID 不合法", http.StatusBadRequest)
		return
	}
	providerWriteMu.Lock()
	defer providerWriteMu.Unlock()
	store, err := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
	if err != nil {
		writeProviderConfigError(w, err)
		return
	}
	store.style = m.providerPackageStyle(store)
	if !store.fileIDs[id] {
		// 只出现在运行期（内置 / auth login / 环境变量）的供应商删不掉也不该删：
		// 它不在这个配置文件里，改的是 opencode 自己的来源。
		writeErr(w, fmt.Sprintf("「%s」由 OpenCode 或其它方式提供，不在配置文件里，无法在这里删除", id), http.StatusNotFound)
		return
	}
	if err := store.deleteProvider(id); err != nil {
		writeErr(w, err.Error(), http.StatusNotFound)
		return
	}
	if err := store.write(m.providerPricingPath()); err != nil {
		writeErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logInfo("[providers] deleted %s", id)
	m.markProviderRestartPending()
	if reloaded, rerr := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath()); rerr == nil {
		reloaded.style = store.style
		store = reloaded
	}
	payload := m.providersPayload(store)
	if payload.Running {
		payload.RestartRequired = true
	}
	writeJSON(w, payload)
}

// handleProviderModels 拉取渠道的可用模型（用于「获取可用模型」）。不落盘。
func (m *AdminMux) handleProviderModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID string `json:"providerId"`
		BaseURL    string `json:"baseURL"`
		Protocol   string `json:"protocol"`
		APIKey     string `json:"apiKey"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	protocol := strings.TrimSpace(req.Protocol)
	apiKey := strings.TrimSpace(req.APIKey)
	if _, ok := providerPackages[providerStyleNative][protocol]; !ok {
		writeErr(w, "不支持的 API 协议", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		writeErr(w, "请先填写合法的 API 地址", http.StatusBadRequest)
		return
	}
	// 密钥没填（或还是掩码）时，用已保存的那份去拉。
	if (apiKey == "" || strings.Contains(apiKey, "••")) && req.ProviderID != "" {
		store, err := loadProviderConfig(m.providerConfigPath(), m.providerPricingPath())
		if err == nil {
			if prev := store.find(req.ProviderID); prev != nil && prev.APIKeySet {
				for _, raw := range []json.RawMessage{store.providers.vals[req.ProviderID], legacyRaw(store, req.ProviderID)} {
					if len(raw) == 0 {
						continue
					}
					if obj, perr := parseOrderedObject(raw); perr == nil {
						for _, key := range []string{"settings", "options"} {
							if settings, ok, _ := obj.object(key); ok && settings != nil {
								if v := rawString(settings, "apiKey"); v != "" {
									apiKey = v
								}
							}
						}
					}
				}
			}
		}
	}
	if apiKey == "" || strings.Contains(apiKey, "••") {
		writeErr(w, "请先填写 API 密钥", http.StatusBadRequest)
		return
	}
	models, err := fetchProviderModels(baseURL, protocol, apiKey)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "models": models})
}

// legacyRaw 返回某个 id 在老 provider 块里的原始对象（没有则 nil）。
func legacyRaw(store *providerConfigStore, id string) json.RawMessage {
	if store.legacy == nil {
		return nil
	}
	return store.legacy.vals[id]
}

// providerFetchedModel 是渠道返回的一个可用模型。
type providerFetchedModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// fetchProviderModels 按协议调用渠道的「模型列表」接口。
func fetchProviderModels(baseURL, protocol, apiKey string) ([]providerFetchedModel, error) {
	endpoint := strings.TrimRight(baseURL, "/") + "/models"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("API 地址不可用：%v", err)
	}
	req.Header.Set("Accept", "application/json")
	switch protocol {
	case "anthropic":
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	case "gemini":
		req.Header.Set("x-goog-api-key", apiKey)
	default:
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	// 渠道在公网（OpenAI/Anthropic/中转站），与版本列表一样要走「加速设置」的代理。
	client := outboundClient(20 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求渠道失败：%v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取渠道响应失败：%v", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("渠道返回 HTTP %d：%s", resp.StatusCode, providerSnippet(body))
	}

	var parsed struct {
		Data []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
		Models []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("渠道返回的不是 JSON 模型列表：%s", providerSnippet(body))
	}
	out := make([]providerFetchedModel, 0, len(parsed.Data)+len(parsed.Models))
	seen := map[string]bool{}
	add := func(id, name string) {
		id = strings.TrimPrefix(strings.TrimSpace(id), "models/")
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		if strings.TrimSpace(name) == "" {
			name = id
		}
		out = append(out, providerFetchedModel{ID: id, Name: name})
	}
	for _, m := range parsed.Data {
		add(m.ID, firstNonEmpty(m.DisplayName, m.Name))
	}
	for _, m := range parsed.Models {
		add(firstNonEmpty(m.ID, m.Name), firstNonEmpty(m.DisplayName, m.Name))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("渠道没有返回任何模型：%s", providerSnippet(body))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > 2000 {
		out = out[:2000]
	}
	return out, nil
}

// providerSnippet 截取响应片段用于报错（压成一行，最多 200 字）。
func providerSnippet(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if s == "" {
		return "（空响应）"
	}
	if len([]rune(s)) > 200 {
		return string([]rune(s)[:200]) + "…"
	}
	return s
}
