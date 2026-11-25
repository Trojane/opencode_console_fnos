# opencode_console

飞牛 OS（fnOS）上的 **OpenCode 控制台**：一个 Go 单体后端 + Vue 3 前端，打包成 FPK 应用，
把 [opencode](https://opencode.ai) 服务托管起来，并提供版本管理、反向代理、设备配对与公网隧道。

## 它能做什么

- **服务托管**：下载 / 切换 / 启动 / 停止 opencode 各个版本，自动捕获启动凭据并注入反向代理
- **统一入口**：一个 TCP 端口对外（默认 8099），根路径反代到本机 opencode；飞牛网关下还能挂在
  `/app/opencodeconsole/opencode/` 子路径（改写 HTML/CSS/JS 基址、屏蔽根作用域 Service Worker）
- **设备配对**：调用 opencode 的 pairing 接口生成二维码与 `auth/connect` 链接，支持局域网直连
- **公网访问**：service 模式 + OpenTunnel，自动获得 `https://<route>.xxx.opentunnel.xyz`
- **工作目录**：把某个已授权目录设为 opencode 的 cwd（新建项目默认落在这里）
- **可观测**：CPU / 内存 / 运行时间、日志实时流、访客列表、网络自检（隐藏入口）

## 目录结构

```
opencode-console-go/
  backend/          Go 后端（module: harness-app/backend）
    *.go            代理、启动器、配对、隧道、日志、鉴权、插件管理…
    embed/          前端产物（构建时由 frontend/dist 拷入，仓库只保留 .gitkeep）
  frontend/         Vue 3 + Vite + TypeScript 控制台界面
opencode-console-fpk/
  manifest          FPK 元信息（版本、入口、权限、service_port）
  cmd/              安装 / 升级 / 卸载 / 配置的生命周期脚本
  config/ wizard/   安装向导与资源声明
  ui/               桌面图标与入口配置（ui/config）
  app/              打包时的应用目录（bin/opencode 启动包装、ui 静态资源）
  plugin/           随包内置的增强插件 opencode-fnos-advanced
  build.sh          一键构建脚本（递增版本号 → 编译 → fnpack 打包）
```

## 构建

### 1. 前端

```bash
cd opencode-console-go/frontend
npm ci
npm run build          # 产物在 dist/
```

### 2. 后端

```bash
cd opencode-console-go/backend
rm -rf embed && mkdir -p embed
cp -R ../frontend/dist/* embed/          # go:embed all:embed 需要目录非空

# 交叉编译到飞牛（x86_64）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -ldflags="-s -w" -o opencode-console .
```

> 只 clone 仓库直接 `go build` 会因为 `embed/` 为空而报 `pattern all:embed: no matching files found`，
> 先把前端产物拷进去即可。

### 3. FPK

```bash
cd opencode-console-fpk
# 需要 fnpack（放到 .tools/fnpack，脚本会用它打包）
./build.sh
```

打包时会自动把 `../opencode-console-go/backend/opencode-console` 拷进 `app/bin/`，
并把 `manifest` 的 `checksum` 更新为 `md5(app.tgz)` —— 手工替换 `app.tgz` 里的二进制时，
这一步必须同步，否则安装校验会失败。

## 运行时约定

| 项 | 说明 |
|---|---|
| 对外端口 | `service_port`（manifest 声明，安装时注入 `TRIM_SERVICE_PORT`，之后持久化到 config.json） |
| opencode 端口 | 默认 13080，仅监听 `127.0.0.1`；开启「局域网直连」或「公网访问」时改绑 `0.0.0.0` |
| 数据目录 | 应用 shares 目录下的 `shares/`，同时作为 opencode 的 `HOME` |
| 网关挂载 | `/app/opencodeconsole`（控制台）、`/app/opencodeconsole/opencode/`（opencode 本体） |

## 版本规则

版本号 `a.b.c` 三段各自只在一种情况下 +1：

| 变更 | 版本号 |
|---|---|
| 新增功能 | `b` + 1（`a.b.0`） |
| 修复 bug | `c` + 1 |
| 发布正式版 | `a` + 1（`a.0.0`） |

当前正式版 **2.0.0**（tag `正式版2`）：统一改名为 opencode、适配 opencode 2.2.x 的网关子路径、
概览精简、桌面图标更换、日志分级分类筛选。

## 许可

内部项目，未附带开源许可。
