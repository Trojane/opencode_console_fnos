# OpenCode 控制台 for 飞牛 fnOS

在飞牛 fnOS 上托管 [opencode](https://opencode.ai) 服务的 Web 控制台：Go 单体后端 + Vue 3 前端，
打包为 FPK 应用。一个端口对外，负责版本管理、进程守护、反向代理、设备配对与公网隧道。

- 控制台：`http://<NAS>:8099`（端口由飞牛安装时分配，默认 8099）
- opencode：默认 `127.0.0.1:14567`，经控制台反代；开启远程访问后同时监听 `0.0.0.0`
- 数据目录：`/var/apps/opencodeconsole/var`，配置文件为其中的 `config.json`

## 功能

| 模块 | 说明 |
| --- | --- |
| 服务托管 | 下载 / 安装 / 切换 / 启动 / 停止 opencode 各版本；始终以 `serve --service` 启动，自动捕获启动凭据并注入反代 |
| 统一入口 | 根路径反代到 opencode；飞牛网关下同时挂在 `/app/opencodeconsole/opencode/` 子路径（改写 HTML/CSS/JS 基址、屏蔽根作用域 Service Worker） |
| 设备配对 | 调用 opencode pairing 接口生成二维码与 `auth/connect` 链接；远程访问开启时只出公网地址 |
| 公网访问 | service 模式 + OpenTunnel，自动获得 `https://<route>.opentunnel.xyz`；关闭后立即断开 |
| 目录 | 授权飞牛共享目录、在文件管理器中打开、设为 opencode 工作目录、修改备份目录（改目录时自动迁移已有备份包） |
| 可观测 | CPU / 内存 / 运行时间、实时日志（分级分类筛选）、访客列表、网络自检 |
| 运维 | 内置终端、账号与登录鉴权、国家/地区镜像源、HTTP 代理设置、opencode 数据备份与恢复 |

## 架构

```
浏览器 / 飞牛 App
      │  8099（飞牛网关或端口直连）
      ▼
┌──────────────────────────────┐
│ opencode-console（Go 单体）   │
│  ├─ 控制台 SPA（go:embed）    │
│  ├─ /api/*  管理接口 + SSE    │
│  ├─ /terminal  WebSocket      │
│  └─ /opencode/*  反向代理 ────┼──▶ opencode（127.0.0.1:14567）
└──────────────────────────────┘
```

前端构建产物通过 `go:embed` 打进二进制，部署时只有一个可执行文件；FPK 里只多一个
`bin/opencode` 启动包装脚本。

## 目录结构

```
.
├── opencode-console-go/
│   ├── backend/            Go 后端（module: opencode-console/backend）
│   │   ├── *.go            代理、启动器、配对、隧道、日志、鉴权、终端…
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
│   ├── build.py            一键构建：前端 → 后端 → FPK（跨平台）
│   └── build_fpk.py        只负责打包与自检（可复现）
└── docs/
    ├── 修改记录.md          每个版本的变更明细
    └── 开发踩坑记录.md      打包 / 运行时踩过的坑与验证方法
```

## 环境要求

| 工具 | 版本 | 用途 |
| --- | --- | --- |
| Go | 1.27+ | 后端编译（`GOOS=linux` 交叉编译） |
| Node.js | 22.12+ | 前端构建、运行时的 npm（安装 opencode 版本） |
| Python | 3.9+ | 打包脚本（无需 fnpack） |

运行时由飞牛平台提供 Node 24（`/var/apps/nodejs_v24/target/bin`），控制台启动时会自动注入 `PATH`。

## 构建

### 一键构建（推荐）

```bash
python tools/build.py                 # x86 包
python tools/build.py --arch arm      # ARM 包
python tools/build.py --arch all      # 两个架构各一个包
```

脚本会依次完成：`npm ci`（首次）/ `npm run build` → 复制 `dist` 到 `backend/embed` →
`GOOS=linux` 交叉编译 → 调用 `tools/build_fpk.py` 打包 → 打印产物大小与 SHA-256。

常用参数：

| 参数 | 说明 |
| --- | --- |
| `--skip-frontend` | 复用已有 `frontend/dist`（只改后端时） |
| `--skip-backend` | 跳过 Go 编译（二进制已就绪，只重新打包） |
| `--out-dir DIR` | 输出目录，默认仓库上一级 |
| `--arch x86\|arm\|all` | 目标架构，默认 `x86` |

`opencode-console-fpk/build.sh` 是同一入口的薄包装，Linux/macOS 下可直接 `./build.sh`。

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

# 4. 打包（可加 --platform arm）
cd ../..
python tools/build_fpk.py
```

直接 `go build` 时若 `embed/` 为空，会报 `pattern all:embed: no matching files found` ——
先把前端产物拷进去。

## 安装

1. 在飞牛「应用中心 → 手动安装」选择 `opencodeconsole_<arch>_<版本>.fpk`；
2. 安装完成后从桌面或应用中心打开「OpenCode 控制台」；
3. 首次进入后在「概览」页下载一个 opencode 版本并点「切换」，服务即启动。

> 手动安装的包未签名。若要分发给其他设备，建议在 GitHub Releases 附上 SHA-256；
> 需要平台签名时可用官方 `fnpack build`（不传 `--nosign`）重新打包。

## 运行时约定

| 项 | 说明 |
| --- | --- |
| 控制台端口 | `manifest.service_port`（默认 8099），安装时由飞牛分配并通过 `TRIM_SERVICE_PORT` 注入 |
| opencode 端口 | 默认 14567；仅在开启远程访问时额外绑定 `0.0.0.0` |
| 应用目录 | `/var/apps/opencodeconsole/target`（`TRIM_APPDEST`） |
| 数据目录 | `/var/apps/opencodeconsole/var`（`TRIM_PKGVAR`），含 `config.json`、日志、已下载版本、备份包 |
| 共享目录 | `config/resource` 声明的 `opencode-console` 共享；默认工作目录为 `<共享>/workspace` |
| 最低 opencode | 2.0.3（更低版本的消息结构不兼容，控制台会拒绝切换） |

生命周期脚本可用的关键环境变量：`TRIM_APPDEST`、`TRIM_PKGVAR`、`TRIM_SERVICE_PORT`、
`TRIM_DATA_SHARE_PATHS`、`TRIM_APPNAME`、`TRIM_APPVER`。脚本里不硬编码安装路径。

## 版本与发布

版本号 `a.b.c`：

| 变更 | 版本号 |
| --- | --- |
| 修复 bug / 小调整 | `c` + 1 |
| 新增功能 | `b` + 1，`c` 归零 |
| 大版本更新 | `a` + 1，`b`、`c` 归零 |

发布前检查清单：

1. 更新 `opencode-console-fpk/manifest` 的 `version` 与 `changelog`；
2. 在 `docs/修改记录.md` 增加对应小节与版本对照表行；
3. `python tools/build.py --arch all`；
4. 在飞牛设备上安装验证：打开控制台、下载/切换 opencode、发一条消息、卸载重装；
5. 打 tag 并在 GitHub Releases 附上 FPK 与 SHA-256。

## 开发

```bash
# 后端（本机调试；Linux 专有的 syscall 在 Windows/macOS 上无法直接跑，建议交叉编译）
cd opencode-console-go/backend
go build ./...

# 前端热更新（Vite 开发服务器；/api、/terminal 需要自行代理到本机运行的后端）
cd opencode-console-go/frontend
npm run dev
```

提交前建议执行 `npm run typecheck`、`npm run lint`、`npm test`。

## 安全说明

- 控制台默认开启密码登录；**从飞牛网关访问会跳过登录**（平台已完成身份校验），端口直连才会校验。
- 开启「远程访问」会把 opencode 通过加密隧道暴露到公网，地址是随机子域名；不需要时请关闭。
- opencode 的 server password 由控制台生成并保存在数据目录，用于内部反代，不需要用户记忆。

## 许可

本项目以 [GPL-3.0](./LICENSE) 发布。你可以自由使用、修改和再分发；分发基于本项目的衍生作品时，
必须以同样的许可证开源，并保留版权声明与修改说明。
