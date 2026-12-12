# AGENTS.md

给在本仓库里工作的 AI 代理（以及新加入的人）看的操作手册。

它不重复 README 的架构讲解（见 `README.md`）与逐版变更（见 `docs/修改记录.md`），
只回答三个问题：**这个功能住在哪些文件里**、**改它要同时改哪些地方**、**哪些坑踩过**。

---

## 1. 项目定位

飞牛 fnOS 上的第三方应用（FPK），一个 Go 单体 + Vue 前端的控制台，用来：

- 下载 / 切换 opencode 的版本（每个版本一个独立目录）；
- 托管 opencode 进程（`opencode serve`），管理凭据、远程访问、配对；
- 反向代理 opencode 到 `/opencode/*` 子路径（含子路径改写、SSE 中继补齐）；
- 管理模型供应商（直接读写 opencode 的 `opencode.json`）；
- 备份 / 恢复 opencode 数据，展示日志与实时监控。

仓库里没有插件系统了（1.0.8 全部删除），不要再把「插件」当成可扩展点。

---

## 2. 目录地图

```
.
├── Makefile                 本地（Windows）构建入口（build / test / check / clean / release）
├── tools/build.py           本地跨平台构建实现（前端 → embed → 交叉编译 → 打包）
├── tools/build_fpk.py       手搓 FPK 与自检（已被 fnpack 取代，仅保留给无 fnpack 的机器）
├── tools/build_on_device.sh **正式构建入口**：在飞牛设备上跑完整链路（前端 → embed → Go → fnpack）
├── opencode-console-go/
│   ├── backend/             Go 后端（module 名是 opencode-console/backend）
│   │   └── embed/           前端产物，仓库里只有 .gitkeep
│   └── frontend/            Vue 3 + Vite + TS + Pinia + Tailwind
├── opencode-console-fpk/    FPK 外壳：manifest / cmd / config / wizard / app
└── docs/                    修改记录.md、开发踩坑记录.md
```

### 后端模块职责（`opencode-console-go/backend/`，32 个非测试 .go）

| 文件 | 负责 |
| --- | --- |
| `main.go` | 启动顺序、信号、PID 文件、监听、把各个 Manager 串起来 |
| `boot.go` | 启动阶段机（`starting → auth → deps → ready`），反代放行判定的唯一来源 |
| `admin.go` | 所有 `/api/*` 路由（一个大 `switch`）+ SPA 静态资源 + 鉴权中间件 |
| `proxy.go` | 反代：子路径改写、注入脚本、CSP 放宽、SSE、等待页、`proxyMount` |
| `sse.go` | SSE 写出、64KB 补齐（网关 / FN Connect 中继）、保活 |
| `opencode_manager.go` | opencode 进程托管：启动/停止/认领、PID、统计、环境变量、陈旧锁清理 |
| `opencode_ops.go` | 停/拉起 opencode 的公共出口 + `stripJSONC` |
| `server.go` | opencode 版本：npm 镜像源、下载、安装、切换、shim、平台包选择 |
| `update.go` | 控制台自身版本检查、Release 说明、opencode 数据备份 / 恢复 / 清理 |
| `providers.go` | 模型供应商：读写 `opencode.json`、价格、推理档位、拉取渠道模型 |
| `profile.go` | 保留键顺序的 JSON 对象读写（供应商写配置时用） |
| `semver.go` | 迷你 SemVer（当前仅 `styleFromVersion` 用到） |
| `pairing.go` | 配对码、二维码、`/api/pair*` |
| `remote.go` | `service.json`、公网隧道地址轮询 |
| `auth.go` | 登录页、cookie 会话、网关身份头、访客记录 |
| `account.go` / `accountvault.go` | DeepSeek 官方账号：OAuth（自持 PKCE）、凭据落盘、多账号 |
| `config.go` | 配置读写与默认值、环境变量覆盖、迁移 |
| `opencode_env.go` | 自定义环境变量的持久化与保留名校验 |
| `quickcmds.go` / `secret.go` | 快捷命令（加密存储）与主密钥 |
| `logging.go` | 统一日志出口（文件 + stdout，带 tag 与 ANSI 处理） |
| `uimsg.go` | 面向用户的错误/提示：`code` + `params`，前端按 code 取文案 |
| `fnos.go` / `visitors.go` / `install.go` / `recover.go` | 飞牛 API、访客、node-pty 安装、panic 兜底 |

### 前端结构（`opencode-console-go/frontend/src/`）

- `views/`：页面（`OverviewView` 概览、`OcSettingsView` opencode 设置、`SettingsView` 控制台设置、`DirectoriesView` 目录、`LogView` 日志），`ViewSwitcher.vue` 按 `?view=` 切页。
- `components/`：对话框与卡片，按域分子目录（`account/`、`directories/`、`overview/`、`providers/`）。
- `serverapi/index.ts`：**唯一的后端接口出口**，所有 `fetch` 都在这里。
- `composables/`：`useI18n.ts`（中英成对）、`useEventStream.ts`（SSE 重连）、其余小工具。
- `stores/`：Pinia（`settings`、`directories`、`account`、`logView`、`toast`）。

---

## 3. 改一个功能要同步改哪些文件

这是最容易漏的地方。同一件事实在多处，按下面的清单逐项过一遍。

### 新增 / 修改一个后端接口

1. `backend/admin.go` 的 `switch` 加 case（路由表就在这里，没有单独的 router 文件）；
2. 实现在对应域的文件里（别往 `admin.go` 里塞业务逻辑）；
3. 出错时用 `writeErrU(w, "err_xxx", "中文原文", "k", v)`，**code 必须同时加到前端 i18n**；
4. `frontend/src/serverapi/index.ts` 加类型 + 方法；
5. 页面里调用，并用 `uiErrText()` 渲染错误。

### 新增 / 修改一条用户可见文案

1. `frontend/src/composables/useI18n.ts`：`const zh = {` 段与 `const en = {` 段**必须成对**加同一个键，否则 `npm run typecheck` 会报 `I18nKey` 不匹配；
2. 后端产生的错误：`backend/uimsg.go` 里加 code，同时在前端两份字典里加同名键（后端只用 code + params，中文原文只作兜底）；
3. 只改文案不动行为时，记得 `npm run typecheck` 会检查键名拼写。

### 新增一个页面 / 视图

1. `frontend/src/views/` 建 `.vue`；
2. `views/ViewSwitcher.vue` 的 `views` 映射里注册（懒加载用 `defineAsyncComponent`，概览页保持静态引入）；
3. `App.vue` 的导航项（`views` 数组）加一项，否则用户点不到；
4. 需要直达链接时在 `router/index.ts` 加 redirect；
5. 中文 + 英文导航文案（`nav_*`）。

### 改 opencode 版本安装 / 切换

- `backend/server.go`：`runNpmInstall`（npm 参数）、`opencodePlatformPkg`（平台包名）、`linkPlatformBinary`（落二进制）、`syncOpencodeShim`（稳定入口）、`Switch`（切版本）；
- 前端 `components/ServerVersionsDialog.vue` + `UpdateSection.vue`；
- 运行时路径变了要同步 `opencode_manager.go` 的 `buildEnv`。

### 改代理 / 子路径相关

- `backend/proxy.go` 的改写函数都是**纯函数**，有测试：`proxy_rewrite_test.go`；
- 改 `injectIntoHTML` / `relaxCSPForInjectedScripts` / `prefixShim` 后必须同步测试里的期望哈希；
- SSE 行为在 `sse.go`，中继补齐常量在 `proxy.go`（`ssePrimeBytes`、`padWindow`、`ssePadQuiet`）。

### 改日志

- 控制台日志一律走 `backend/logging.go` 的 `logInfo` / `logWarn` / `logError`，行格式
  `[Console] <时间> [LEVEL] message`；opencode 子进程输出由 `opencodeLogWriter` 原样透传，
  **没有前缀**，日志页据此区分两类来源（`frontend/src/views/LogView.vue` 的 `CONSOLE_LINE`）。
- 不要为了「让用户看到」而给 opencode 输出加前缀，也不要改回 `[OpenCode]`：那会和
  opencode 服务同名，用户会以为日志里只有 opencode 的。
- `/api/*` 的失败由 `admin.go` 的 `logAPIFailures` 中间件统一记录（4xx → WARN，5xx → ERROR），
  新增接口不需要再手写日志；需要更多上下文时在 handler 里补一条即可。

### 改配置项

1. `backend/config.go` 的 `Config` 结构体 + `defaultConfig()`；
2. 前端 `views/SettingsView.vue` 或 `OcSettingsView.vue` 加控件；
3. `frontend/src/stores/settings.ts` 与 `serverapi/index.ts` 的类型；
4. 中英文案；
5. 若涉及迁移，`config_migrate_test.go` 有先例。

### 改模型供应商

- 后端 `backend/providers.go`（写配置的两种形态、价格、推理档位）+ `profile.go`（键序保持）；
- 前端 `components/providers/`（`ProviderManagerDialog` / `ProviderEditor` / `ModelPickerDialog`）+ `OcSettingsView.vue` 的卡片；
- 测试在 `providers_test.go`。

### 发版（每次用户可见改动）

1. `opencode-console-fpk/manifest`：每个 patch 只改 `version`；**发版前清空旧的 `changelog`，只写当前版本的用户可感知变更**（应用中心只展示当前版本；不要保留历史汇总，也不要在值里加 `#` 等注释符号）；
2. `docs/修改记录.md`：新版本小节 + 底部对照表行；
3. 构建：在飞牛设备上跑 `bash tools/build_on_device.sh`（见「构建与验证」）；
4. 归档到 `\\fnos-vm\workspace`（即测试机的 `/vol1/1000/workspace`），文件名 `opencodeconsole_x86_<version>.fpk`；脚本已自动放到那里；
5. 提交并推 `dev`。

---

## 4. 版本号规则

版本格式 `a.b.c`。

| 场景 | 变化 |
| --- | --- |
| 本地打包（测试/验证） | `c + 1`，例如 `1.1.5 → 1.1.6` |
| 推送到远程非 `main` 分支 | 不改变版本号 |
| 推送到 `main` 分支 | 默认 `b + 1`、`c = 0`；补丁发版可 `a.b.(c+1)`（例如 `1.4.0 → 1.4.1`，由维护者指定） |
| 大版本 | `a + 1`，只由维护者决定，代理不得自行升 |

**正式版 changelog 写法**：面向用户，按「新增 / 修复 / 移除与变更」三段归纳，写清行为变化和影响，不按版本逐条罗列实现细节；写入 `docs/修改记录.md` 对应版本小节（GitHub Release 正文由 `tools/extract_release_notes.py` 从该小节提取），manifest 的 `b` 级汇总用同一口径的一句话概括。

用户指定版本号时，以上规则不适用，以用户指定为准。合入 `main` 前先运行 `python tools/bump_version.py --message "..."`：脚本按 `a.(b+1).0` 改 `opencode-console-fpk/manifest` 的 `version`，并用 `--message` **覆盖** `changelog`（应用中心只展示当前版本，不保留历史汇总），同时拒绝已存在的 `v<version>` tag。提交后先推 Gitea `origin/dev`，再推 GitHub `github/dev`，最后 fast-forward `main` 并推送；`release.yml` 只要求 main 上的版本号递增（允许维护者指定的补丁版）。

**Gitea 只保留源代码**：分支、提交、tag 可以推；不要在 Gitea 创建带附件的 Release，也不要把 FPK/EXE/ZIP 等构建产物上传或保存在 Gitea。正式二进制只由 GitHub Actions 构建并发布，或留在 219 的构建目录。

## 5. 构建与验证

**源码只有一份，在设备的共享目录里**：Windows 侧 `\\fnos-vm\workspace\opencode_console`，
设备侧 `/vol1/1000/workspace/opencode_console`。前端依赖、Go 工具链、打包全在设备上跑，
Windows 侧只负责改代码（不要在那边的共享目录里跑 `npm run build`，那里的
`node_modules` 是 Linux 版）。

### 正式构建（设备上）

```bash
cd /vol1/1000/workspace/opencode_console
bash tools/build_on_device.sh                  # 前端 → embed → Go 编译 → fnpack 打包
bash tools/build_on_device.sh --skip-frontend  # 只重编后端 + 打包
bash tools/build_on_device.sh --skip-backend   # 只重新打包
```

产物自动落到 `/vol1/1000/workspace/opencodeconsole_x86_<version>.fpk` 并打印 SHA-256。
脚本内已固定：`PATH` 加 `/usr/local/bin` 与 `/var/apps/nodejs_v24/target/bin`、`GOTOOLCHAIN=local`、
`GOMODCACHE` / `GOCACHE` / `npm_config_cache` 指向 `/vol1/1000/workspace/.tools/`、打包前 `chmod +x` 并删掉 `.tools/`。

工具链位置（都已装好，不需要重装）：

| 工具 | 路径 | 版本 |
| --- | --- | --- |
| Go | `go`（应用中心 `go-1.24`，软链到 `/usr/local/bin/go`） | go1.24.13 linux/amd64 |
| node / npm | `/var/apps/nodejs_v24/target/bin` | 24.22.3 / 11.19.1 |
| fnpack | `/usr/local/bin/fnpack` | 1.2.4 |

`backend/go.mod` 声明 `go 1.24`，与商店里的 Go 对齐；脚本导出 `GOTOOLCHAIN=local`，
避免 go 去 `proxy.golang.org` 下载更高版本工具链（国内网络下那条路必超时）。

### 本地（Windows）构建 —— 仅备用

```bash
$env:GO_BIN='C:\Users\Troja\WorkBuddy\2026-11-23-20-46-21\goroot\go\bin\go.exe'
python tools\build.py --out-dir dist-fpk
```

`tools/build.py` 参数：`--arch x86|arm|all`（默认 x86）、`--skip-frontend`、`--skip-backend`、`--out-dir`。
它走 `tools/build_fpk.py` 手搓 FPK，**不产生 fnpack 的 `checksum`**，只适合快速验证编译是否通过。

`make` 目标（`make` / `make test` / `make check` / `make clean` / `make release V=x.y.z`）同样属于本地链路。

### 后端测试只能在 Linux 跑

`backend` 直接调用了 Linux 专有 API（`syscall.Kill`、`syscall.Getpgid`、
`syscall.SysProcAttr{Setpgid}`、`syscall.Statfs`、`/proc/*`），没有 build tag 隔离，
**在 Windows / macOS 上连编译都过不去**，`go test` 自然跑不了。

替代手段（Windows 上做类型检查）：

```bash
cd opencode-console-go/backend
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go vet ./...
```

要真跑测试，把仓库拷到 Linux（NAS、容器、CI）上 `cd backend && go test ./...`。

现有测试：`proxy_test.go`（`patchJSBase`）、`proxy_rewrite_test.go`（子路径改写、注入、CSP、`proxyMount`）、`update_rules_test.go`（版本比较、备份命名、路径归属）、`semver_test.go`、`providers_test.go`、`config_migrate_test.go`、`backupdir_migrate_test.go`。

### 前端

```bash
cd opencode-console-go/frontend
npm run typecheck   # vue-tsc --noEmit，删了类型字段后靠它找残留引用
npm run lint
npm test            # vitest
npm run check       # 三个一起
```

---

## 6. 坑（每次都要防的）

### 构建

- **先编前端再拷 `embed`**：顺序反了，二进制里就是上一次的前端。`tools/build_on_device.sh` 已经按正确顺序做，别手写流程。
- `embed` 目录必须非空（`go:embed all:embed`），仓库里靠 `.gitkeep` 撑着；`make clean` 会保留它。
- **共享目录写入的文件权限是 `000`**：Windows 经 SMB 建的文件/目录一律 `----------`（`/vol1` 是 btrfs `trimacl`，`umask` 改不动）。`build_on_device.sh` 开头会 `chmod -R u+rwX`，并且给 `app/bin/*`、`cmd/*`、`build.sh` 补 `chmod +x`。手工跑 fnpack 前必须自己补，否则报 `.tools/fnpack: permission denied`。
- **不要在共享目录里共用 `node_modules`**：Windows 装的是 win32 原生二进制（esbuild/rollup），Linux 上跑不了，反之亦然。设备上的 `node_modules` 由设备自己 `npm ci` 生成（198MB），Windows 侧不要再往里装。
- `manifest` 的 `platform` 由打包器按目标架构覆盖，源码里固定 `platform=x86`；**不要**为了出 arm 包去改源码里的这一行。
- `opencode-console-fpk/app/bin/opencode-console` 是**构建产物**，不要从本地同步到设备：`tools/remote_219.sh sync` 已排除它、`backend/embed/*`、`.tools/` 与 `*.fpk`。用 `--skip-backend` 前，`tools/build_on_device.sh` 会执行 `bin/opencode-console --version` 与 manifest 比对，不一致直接失败（1.3.2 就发生过包里装 1.2.1 二进制的事故）。
- `maintainer` / `distributor` 在应用中心是**纯文本渲染**，填 URL 会原样显示成链接。只写名字。
- `fnpack build` 会重写 `manifest`（`key = value` 带空格、`changelog` 包成 `"""…"""`、追加 `checksum = <md5(app.tgz)>`），所以包里的 `manifest` 和仓库里的长得不一样属正常。
- `wizard/install` 不能是空数组（应用中心报「数据包不完整」），本项目直接不放这个文件。

### Git / 提交

- PowerShell 里 `git commit -m "中文"` 会把中文写成 `?`。用 `git commit -F <UTF-8 文件>`（文件用 `[IO.File]::WriteAllText(path, text, (New-Object Text.UTF8Encoding($false)))` 写，无 BOM）。
- 校验提交信息：`git log -1 --format=%B` 在 PowerShell 里显示乱码属控制台编码问题，用 `python -c "import subprocess; print(subprocess.run(['git','log','-1','--format=%B'],capture_output=True).stdout.decode('utf-8'))"`。
- `git push` 会把 stderr 当错误显示、返回非 0，属误报；用 `git status -sb` 确认是否已同步。
- 仓库统一 LF（`.gitattributes` 里 `Makefile`、`*.sh`、`*.go`、`*.py` 都是 `eol=lf`）。`cmd/` 与 `wizard/` 下的脚本带 CRLF 会让飞牛报 `bad interpreter`。

### 编辑文件

- 批量改中文/制表符文件时，`edit` 工具常匹配失败。稳妥做法是写 python 脚本按锚点替换，并断言 `count == 1`，失败就整文件不写。
- 用 python 打印中文前先 `sys.stdout.reconfigure(encoding="utf-8")`，否则 GBK 控制台会抛 `UnicodeEncodeError`。

### 运行时

- opencode 的路径只通过 `opencode_manager.go` 的 `buildEnv` 暴露（当前版本 `node_modules/.bin`）。**不写系统 PATH**，所以外部进程（如 magpie）默认找不到控制台装的 opencode。
- 回环地址（`localhost` / `127.0.0.0/8` / `::1`）必须直连，见 `httpclient.go` 的 `outboundTransport`；别把本机调用绕到代理上。
- 工作目录必须显式配置，且绝不回退到应用安装目录（`/volx/@appcenter/...` 是只读代码目录）。
- 数据目录 `var` 是符号链接，`rm -rf "$TRIM_PKGVAR"` 删不掉真实数据（见 `docs/开发踩坑记录.md` 第 13 条）。

---

## 7. 交付检查表

改动完成、准备交付时逐条确认：

- [ ] `npm run typecheck` 通过（删过类型字段的话，这一步是必需的）
- [ ] `npm run lint` 没有新增 warning
- [ ] 前端 `npm test` 通过；后端在设备上 `cd opencode-console-go/backend && go test ./...` 通过
- [ ] 新增文案中英成对
- [ ] 删掉的接口 / 字段没有残留引用（`grep` 一遍旧名字）
- [ ] `manifest` 的 `version` 已更新；仅当 `b` 变化时在 `changelog` 前加一条汇总；`docs/修改记录.md` 有对应小节与对照表行
- [ ] 包已用 `bash tools/build_on_device.sh` 构建、SHA-256 已记录、已归档到 `\\fnos-vm\workspace`
- [ ] 提交信息用 `git commit -F`，已推 `dev`（GitHub 需带 `-c http.proxy=http://192.168.6.180:7890`）
