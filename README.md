# OpenCode 控制台 for 飞牛 fnOS

在飞牛 fnOS 上托管 [opencode](https://opencode.ai) 的 Web 控制台。后端是一个 Go 单体进程
（前端用 `go:embed` 打进二进制），外壳是 FPK 应用包。它负责下载与切换 opencode 版本、
守护进程、反向代理、设备配对与公网隧道、共享目录授权、日志与监控、数据备份恢复。

- 控制台：飞牛网关入口 `/app/opencodeconsole`，或端口直连 `http://<NAS>:8099`
- opencode：默认 `127.0.0.1:14567`，只经控制台反代；开启远程访问后额外绑定 `0.0.0.0`
- 数据目录：`/var/apps/opencodeconsole/var`，配置为其中的 `config.json`

## 功能

| 模块 | 说明 |
| --- | --- |
| 版本管理 | 从 npm 镜像下载 `@opencode/cli` 任意版本、切换、删除；低于 2.0.3 的版本拒绝切换 |
| 服务托管 | 始终以 `serve --service` 启动；预生成 server password 写入 `service.json`，自动捕获启动凭据供反代使用 |
| 统一入口 | 控制台 SPA 与 `/opencode/*` 反代同源同前缀；改写 HTML/CSS/JS 基址、登记内联脚本的 CSP 哈希、屏蔽根作用域 Service Worker |
| 设备配对 | 调 opencode 的 pairing 接口生成二维码与 `auth/connect` 链接；远程访问开启时只出公网地址，隧道未就绪则显示「正在设置远程访问」 |
| 公网访问 | service 模式 + OpenTunnel，自动获得 `https://<route>.opentunnel.xyz`；关闭即断开 |
| 目录 | 授权飞牛共享目录、在文件管理器中打开、设为 opencode 工作目录、修改备份目录（改目录时自动迁移已有备份包） |
| 模型供应商 | 在控制台内增删改 opencode 的模型渠道（供应商 / 中转站 / 自建网关）与价格，保存后重启 opencode 生效 |
| 可观测 | CPU / 内存 / 运行时间（SSE 推送）、分级分类的实时日志、访客列表、`/_diag` 网络自检页 |
| 运维 | 内置 Web 终端、登录鉴权、账号（DeepSeek 官方 OAuth）、npm 镜像源、HTTP 代理、opencode 数据备份与恢复 |

## 架构

两条独立的进站通道，共用同一套 Handler：

```
飞牛网关（trim_http_cgi）
      │  unix socket  /var/apps/opencodeconsole/opencodeconsole.sock
      ▼
┌────────────────────────────────────────────────────┐
│ opencode-console（Go 单体，单进程）                 │
│                                                    │
│  入口 A：admin socket → /api/*、SPA、/opencode/*    │
│  入口 B：TCP :8099    → 同一 Handler（端口直连）    │
│                                                    │
│  ├─ /                控制台 SPA（go:embed + .gz）   │
│  ├─ /api/*           管理接口 + SSE 推送            │
│  ├─ /terminal        WebSocket（bash + xterm）      │
│  ├─ /health          FPK 端口探测                   │
│  └─ /opencode/*  ──── 反向代理 ──▶ 127.0.0.1:14567  │
└────────────────────────────────────────────────────┘
```

`/opencode/*` 在网关入口下挂在 `/app/opencodeconsole/opencode` 子路径：进站剥前缀、
出站给跳转与静态资源补前缀。opencode 只认根路径，剥干净才能命中它的 `/`、`/api`。

## 关键技术实现

### 启动流水线（`boot.go` + `main.go`）

反代在 opencode 之前就开始监听，因此「能不能放行」由一个阶段机统一裁决，而不是各自
判断：

```
starting → auth → deps → ready
                 ↘ auth-failed / disabled / not-installed / failed
```

放行条件是唯一入口 `reverseProxy.state()`：流水线到 `ready` **且** opencode 端口在监听
**且** 本代会话凭据已落定（`SessionSettled`）。任一不满足就出等待页，页面轮询 `/_ready`。
`not-installed`（没下载过 opencode）、`auth-failed`（拿不到凭据）这类需要用户动手的
阶段，等待页会直接给出去概览页下载 / 重试的指引。

### opencode 进程托管（`opencode_manager.go` / `remote.go`）

- 启动命令固定 `opencode serve --port <port>`，再按需要追加 `--service`；开启远程访问时
  追加 `--hostname 0.0.0.0`。
- 对齐桌面端：`--service` 是常驻形态，公网开关只是 `service.json` 里的一个设置。因此
  server password 必须由控制台**预生成**并写入 `$XDG_CONFIG_HOME/opencode/service.json`，
  再通过 `OPENCODE_SERVER_PASSWORD` 下发给子进程 —— service 模式不会把它打到日志里。
- 非 service 场景仍保留日志捕获：`tokenScanner` 包裹子进程 stdout/stderr，一边原样转写到
  全局日志，一边扫出 `?token=XXX` 供反代注入 cookie。
- 控制台重启时若发现端口上已有 opencode（`AdoptExisting`），就读 `service.json` 的密码
  认领它，而不是杀掉重来 —— 避免升级控制台打断用户会话。
- 工作目录必须显式配置，且**绝不回退**到应用安装目录（`/volx/@appcenter/<app>` 是只读的
  代码目录，回退会让新项目落到那里）。未配置时启动直接报错并提示去「设置 → 工作目录」。

### 子路径反向代理（`proxy.go`）

opencode 的前端假定自己挂在站点根，塞进 `/app/opencodeconsole/opencode/` 需要一整套改写：

| 问题 | 处理 |
| --- | --- |
| HTML 里的绝对路径 | `rewriteAbsPaths` 补前缀 |
| 前端 bundle 里写死的 `location.origin` / `/` | `patchJSBase` 改写服务基址 |
| 严格 CSP 挡掉注入脚本 | `relaxCSPForInjectedScripts` 把内联脚本的 SHA-256 登记进 CSP |
| 根作用域 Service Worker 会接管整个飞牛域名 | 子路径下 `/sw.js` 直接 404 |
| `Content-Length: -1` 的 chunked 写请求被 Node 读成空 body | 先读满（上限 64MB）再带明确长度转发 |
| `POST /api/session` 空 body | 补 `{}`，避免 opencode 报 `Expected object` |
| 上游把「有代理」当风险（市场 / 技能中心） | 转发前删掉 `Forwarded`、`X-Forwarded-*`、`X-Real-Ip`、`Cf-Connecting-Ip` |
| 上游压缩影响 SSE 时序 | 强制 `Accept-Encoding: identity` |

### SSE 经飞牛网关 / FN Connect 中继时的 30 秒延迟

中继通道按字节攒够一批才往下转发。opencode 的连接首帧（`server.connected`）只有一百多
字节，会被压在中继缓冲里，客户端等不到事件就报「无法访问此服务器」。控制台的做法：

- 经网关的 SSE（`viaGw`）在**首个真实事件写出时**，用 SSE 注释行把这一批补到 64KB 再
  Flush，让首帧跟着一起出去；
- 之后每 3 秒把「这一批」补到 64KB；上游静默 1.2 秒后也补一次；
- 空闲时只保留 1KB / 8 秒的保活注释；
- 局域网与端口直连不做补齐，行为与以前完全一致；
- 连接级诊断日志 `[sse] start/end` 记录 `viaGw`、`real`/`pad` 字节数、写入次数、
  相邻写出最大间隔（`gapMax`），用于区分「服务端没写出」和「通道在攒批」。

### 设备配对与公网隧道（`pairing.go` / `remote.go`）

- 配对码由 opencode 自己签发（`POST /api/pair`，默认 5 分钟有效），控制台负责渲染二维码
  与 `auth/connect` 链接。
- 一键配对：`POST /api/pair/quick` 先打开远程访问并保存，需要时重启一次 opencode，再等隧道
  地址（最多 30 秒）。隧道未就绪时**不再回退局域网地址**，界面显示「正在设置远程访问」，
  地址就绪后自动换码 —— 与桌面端一致。
- 隧道地址从 opencode 的 `/api/info` 里挑 `.opentunnel.` 的 URL；后台 `pollTunnel` 前 1 分钟
  每秒轮询、之后每 5 秒，最多 5 分钟。

### 模型供应商（`providers.go` / `profile.go`）

- 直接改 opencode 的 `opencode.json`：opencode 2.2+ 写 `providers` + `@opencode/ai/providers/*`，
  2.0 / 2.1 退回 `aisdk:@ai-sdk/*`；推理档位写 `variants[{id, settings.reasoningEffort}]`
  （`body` 形态在 2.0.0 上会被整块忽略）。
- 写前备份为 `opencode.json.provider-bak`；读接口只回掩码，明文密钥不出后端。
- `profile.go` 只保留「保留键顺序的 JSON 对象读写」：手写 JSON 时键序与用户原文一致，
  避免整份配置文件被重排。
- 改完需要重启 opencode 才生效（控制台会提示）。

### 鉴权模型（`auth.go`）

- 两种进站身份：**飞牛网关**（认 `X-Trim-Userid` 等身份头，平台已完成登录）与**端口直连**
  （校验控制台自己的 cookie）。
- cookie 是 `expireTs.nonce.mac`，HMAC 密钥为 `password + "\x00" + session.key`，`session.key`
  持久化在数据目录 —— 控制台重启不会让已登录的浏览器失效。
- 网关身份头**只在 admin socket 那条线上认**：socket 不在网络上暴露，只有本机网关进程能连；
  TCP 端口线在局域网内可达，认这些头等于把鉴权交给客户端自己声明。
- 登录有效期默认 4 小时（`auth_ttl_hours`），上限 720 小时。

### 前端（`frontend/`）

- `base: './'`：部署前缀（`/app/opencodeconsole`）只有运行期才知道，后端在返回 HTML 时注入
  `<base>`，所以构建产物不能烘焙绝对路径。
- `precompressAssets()` 给 >1KB 的 js/css 生成 `.gz` 兄弟文件，后端按 `Accept-Encoding`
  直接发并带 `Vary`；`index.html` 不预压，因为它每次都要注入 `<base>`。
- `VITE_TERMINAL=0` 时把 `TerminalView.vue` alias 到空实现，xterm 整个不进产物。
- 中英双语在 `composables/useI18n.ts` 里成对维护；后端错误统一带 `code` + `params`，
  前端按 code 取文案，取不到才用后端给的中文原文兜底。

## 目录结构

```
.
├── Makefile                唯一构建入口（build / test / check / clean / release）
├── AGENTS.md               代理与新人操作手册：模块职责、改功能的同步清单、踩坑
├── opencode-console-go/
│   ├── backend/            Go 后端（module: opencode-console/backend）
│   │   ├── main.go         启动顺序与信号处理
│   │   ├── proxy.go        反代、子路径改写、SSE 处理、等待页
│   │   ├── admin.go        ~70 条 /api/* 路由
│   │   ├── boot.go         启动阶段机与放行判定
│   │   ├── opencode_manager.go  进程托管、状态与统计
│   │   ├── remote.go       service.json 与隧道地址
│   │   ├── pairing.go      配对码与二维码
│   │   ├── server.go       版本安装 / 切换 / npm 镜像
│   │   ├── update.go       版本检查、备份与恢复
│   │   ├── auth.go         登录鉴权与网关身份
│   │   ├── terminal.go     Web 终端（-tags noterminal 可整体剔除）
│   │   └── embed/          前端构建产物（仓库只保留 .gitkeep）
│   └── frontend/           Vue 3 + Vite + TypeScript + Pinia + Tailwind
├── opencode-console-fpk/   FPK 外壳
│   ├── manifest            应用元信息（版本、入口、端口、兼容范围）
│   ├── cmd/                安装 / 升级 / 卸载 / 配置生命周期脚本
│   ├── config/             privilege（运行用户）、resource（共享目录与 API 权限）
│   ├── wizard/             uninstall / upgrade 向导（install 已移除）
│   ├── app/                bin/opencode 启动包装、ui/ 桌面入口与图标
│   ├── ICON.PNG            64×64 应用图标
│   └── ICON_256.PNG        256×256 应用图标
├── tools/
│   ├── build.py            构建实现：前端 → embed → 交叉编译 → 打包（跨平台）
│   └── build_fpk.py        只负责打包与自检（可复现）
└── docs/
    ├── 修改记录.md          每个版本的变更明细
    └── 开发踩坑记录.md      打包 / 运行时踩过的坑与验证方法
```

## 环境要求

| 工具 | 版本 | 用途 |
| --- | --- | --- |
| Go | 1.27+ | 后端编译（交叉编译到 `linux/amd64`；本项目只发布 x86 包） |
| Node.js | 22.12+ | 前端构建；运行时由飞牛提供 Node 24 用于安装 opencode |
| Python | 3.9+ | 打包脚本（不依赖官方 fnpack） |

运行时由飞牛平台提供 Node（`/var/apps/nodejs_v24/target/bin`），控制台启动时会自动探测
`v24` / `v22` / `v20` 并注入 `PATH`。

## 构建

### 一键构建（推荐）

标准入口是根目录的 `Makefile`（CI、发版、本地都用它）：

```bash
make                  # x86 包（默认，也是唯一对外发布的架构）
make test             # 前端测试 + 后端测试
make check            # go vet + typecheck + lint + test
make release V=1.1.0  # 校验 manifest 版本一致 → check → 构建
make clean            # 清产物（不动 node_modules）
```

没有 `make` 的机器（Windows）直接调同一个实现：

```bash
python tools/build.py                 # x86 包（默认，也是唯一对外发布的架构）
python tools/build.py --arch arm      # ARM 包（自行构建用，不对外发布）
python tools/build.py --arch all      # 两个架构各一个包（自行构建用）
```

> 本项目只适配并发布 x86（amd64）包。`--arch arm` 仍可用（Go 天然支持交叉编译到
> `linux/arm64`），但 ARM 包不做适配验证、不归档、不发 Release。

脚本依次完成：`npm ci`（`node_modules` 不存在时）/ `npm run build` → 清空并复制 `dist` 到
`backend/embed` → `GOOS=linux` 交叉编译 → 调 `tools/build_fpk.py` 打包 → 打印产物大小与
SHA-256。**顺序不能颠倒**：先编后拷会让二进制里缺前端资源。

| 参数 | 说明 |
| --- | --- |
| `--skip-frontend` | 复用已有 `frontend/dist`（只改后端时） |
| `--skip-backend` | 跳过 Go 编译（二进制已就绪，只重新打包） |
| `--out-dir DIR` | 输出目录，默认仓库上一级 |
| `--arch x86\|arm\|all` | 目标架构，默认 `x86`（对外发布只用 x86） |

`GO_BIN` / `NPM_BIN` 可覆盖可执行文件路径（例如 Go 不在 `PATH` 里时）。
`opencode-console-fpk/build.sh` 是同一入口的薄包装。

### 分步构建

```bash
# 1. 前端
cd opencode-console-go/frontend
npm ci
npm run build

# 2. 把产物放进 embed（go:embed all:embed 要求目录非空）
cd ../backend
rm -rf embed && mkdir embed && touch embed/.gitkeep
cp -R ../frontend/dist/* embed/

# 3. 交叉编译
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o ../../opencode-console-fpk/app/bin/opencode-console .

# 4. 打包（可加 --platform arm 自行构建 arm 包）
cd ../..
python tools/build_fpk.py
```

`embed/` 为空时直接 `go build` 会报 `pattern all:embed: no matching files found`。
打包脚本固定了 tar/gzip 的时间戳，同样的输入产出同样的字节（可用 SHA-256 校验）。

## 安装

1. 飞牛「应用中心 → 手动安装」选择 `opencodeconsole_<arch>_<版本>.fpk`；
2. 安装完成后从桌面或应用中心打开「OpenCode 控制台」；
3. 首次进入后在「概览」页下载一个 opencode 版本并点「切换」，服务即启动。

> 手动安装的包未做平台签名。分发时建议在 Release 附上 SHA-256；需要签名可用官方
> `fnpack build`（不传 `--nosign`）重新打包。

## 运行时约定

| 项 | 说明 |
| --- | --- |
| 控制台端口 | `manifest.service_port`（8099），安装时由飞牛分配并通过 `TRIM_SERVICE_PORT` 注入；同时作为 TCP 直连监听端口 |
| opencode 端口 | 默认 14567；仅在开启远程访问时额外绑定 `0.0.0.0` |
| 应用目录 | `/var/apps/fun.baozai.oc/target`（`TRIM_APPDEST`），只读代码目录 |
| 数据目录 | `/var/apps/fun.baozai.oc/var`（`TRIM_PKGVAR`）：`config.json`、日志、已下载版本、备份包、`session.key`、`master.key` |
| opencode HOME | `<数据目录>/opencode_client/opencode`，让 `~/.opencode` 与会话数据随卸载一起走 |
| 共享目录 | `config/resource` 声明的 `fun.baozai.oc` 共享；默认工作目录为 `<共享>/workspace` |
| 最低 opencode | 2.0.3（更低版本读新版会话会在解码阶段报错） |

`config.json` 里的主要字段：`opencodePort`、`proxyPort`、`authEnabled`、`password`、
`authTTLHours`、`npmRegistry`（`aliyun` / `tencent` / `huawei` / `npmjs`）、`opencodeVersion`、
`workspace`、`backupDir`、`remoteTunnel`、`remoteRoute`、`opencodeMemLimit`、`proxyEnabled` /
`proxyAddr`、`opencodeEnvEnabled`。

生命周期脚本可用的环境变量：`TRIM_APPDEST`、`TRIM_PKGVAR`、`TRIM_SERVICE_PORT`、
`TRIM_DATA_SHARE_PATHS`、`TRIM_APPNAME`、`TRIM_APPVER`。脚本里不硬编码安装路径。

## 开发

改代码前先看 [`AGENTS.md`](./AGENTS.md)：里面按模块列了每个功能住在哪些文件，
以及「改一个功能要同步改哪些地方」的清单（路由、类型、文案、文档六处最容易漏）。

```bash
make check        # 提交前跑这个：go vet + typecheck + lint + test
make test         # 只跑测试
```

手工执行时：

```bash
# 后端（Linux 专有的 syscall 在 Windows/macOS 上无法直接跑，建议交叉编译验证）
cd opencode-console-go/backend
go build ./...
go vet ./...
go test ./...     # 只能在 Linux 上跑，见下

# 前端
cd opencode-console-go/frontend
npm run dev        # 仅 Vite 开发服务器，/api 与 /terminal 需自行代理到本机后端
npm run typecheck
npm run lint
npm test
```

后端直接调用了 Linux 专有 API（`syscall.Kill`、`Getpgid`、`SysProcAttr.Setpgid`、
`Statfs`、`/proc/*`），没有 build tag 隔离，**在 Windows / macOS 上连编译都过不去**。
Windows 上做类型检查用交叉编译的 `go vet`：

```bash
cd opencode-console-go/backend
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go vet ./...
```

要真跑后端测试，把仓库拷到 Linux（NAS / 容器 / CI）上 `cd backend && go test ./...`。

## 安全说明

- 控制台默认开启密码登录；**从飞牛网关访问会跳过登录**（平台已完成身份校验），端口直连
  才会校验。日志里出现 `[auth] no password configured - login auth disabled` 表示开了鉴权
  但没设密码 —— 此时登录校验整体关闭。
- 开启「远程访问」会把 opencode 通过加密隧道暴露到公网（随机子域名），不需要时请关闭。
- opencode 的 server password 由控制台生成并保存在数据目录，仅用于内部反代，不需要用户记忆。
- 内置终端直接执行 `/bin/bash`，等同于该应用用户的 shell 权限；不需要时可用
  `-tags noterminal` 编译不含终端的版本。
- 供应商 API Key 以明文写入 opencode 的配置（opencode 必须能读），接口只回掩码。

## 版本与发布

日常开发在 `dev` 分支进行；把 `dev` 合并到 `main` 时才发版。发布前检查清单：

1. 更新 `opencode-console-fpk/manifest` 的 `version` 与 `changelog`；
2. 在 `docs/修改记录.md` 增加对应小节与版本对照表行；
3. `python tools/build.py`（只出 x86 包）；
4. 在飞牛设备上安装验证：打开控制台、下载/切换 opencode、发一条消息、卸载重装；
5. 把 `dev` 合并到 `main`，推 tag（`v<版本>`）到 GitHub，然后在 GitHub 上创建并发布对应
   Release：工作流会校验 tag 与 manifest 的 `version` 一致，自动构建 x86 包并挂到该
   Release 上（含 `SHA256SUMS.txt`）。

## 鸣谢

- [OpenCode](https://opencode.ai)：本控制台托管与代理的服务本体。
- 飞牛开发者群的群友：问题定位、实机验证与建议。
- [shuangji66/dsh](https://github.com/shuangji66/dsh)：DeepSeek Harness 控制台（dsh）。
  本控制台的不少交互与实现（如网关身份头与登录鉴权、子路径反代、日志分级、快捷指令加密、
  多版本服务管理等）参考了该项目，特此致谢。

## 许可

本项目以 [GPL-3.0](./LICENSE) 发布。你可以自由使用、修改和再分发；分发基于本项目的衍生
作品时，必须以同样的许可证开源，并保留版权声明与修改说明。
