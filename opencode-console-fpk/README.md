# OpenCode 控制台 FPK（v1.1.13）

一个用于飞牛 NAS（fnOS）的原生 FPK 应用，用来安装、管理和监控 OpenCode。**v1.1.13 基于 DeepSeek Opencode 控制台源码（Go + Vue3）重构**：完整移植 Opencode 后端（config/logging/sse/fnos/server 版本管理等核心模块，全局业务替换 opencode→opencode）与 Vue3 前端（embed 进 Go 单二进制），保留 Opencode 全部功能模块（账号、终端、插件市场、备份、访客、鉴权等）。

> **架构**：单个自包含 Go 二进制（静态编译，无 Node 运行时依赖）＝ 反代（TCP 端口直出 opencode Web UI）+ 控制台（Unix socket，飞牛网关转发）。版本下载直接调用平台 node24 自带的 npm（`cmd/main` 注入 PATH），机制与 Opencode 真机一致。

> **手机端适配**：Opencode Vue 前端原生支持响应式与深浅主题。

## 功能（仿 Opencode 控制台）

界面为左侧可折叠侧边栏 + 右侧内容区，四个页面：**概览 / 设置 / 日志 / 关于**，右下角可切换浅色/深色/跟随系统主题。

### 概览页

- **服务资源卡片**：CPU 使用率、内存占用、进程 PID、运行时间的实时展示；启动/停止/重启按钮；一键在新标签页进入 OpenCode Web UI
- **部署版本卡片**：当前部署版本、已下载版本列表；检查更新、选择版本入口
- **镜像源与网络卡片**：当前 npm 镜像源、代理状态、OpenCode 端口、控制台版本的速览与快速连通性测试
- 状态通过 **SSE（`/api/opencode/stream`）实时推送**，无需轮询

### 版本管理弹窗

- 从镜像源拉取全部可安装版本，支持版本号搜索、隐藏 alpha 版本
- 每个版本有“使用中 / 已安装 / alpha”标签
- **下载**：后台 npm 安装，实时显示下载阶段（解析/下载/解压/安装/校验）与百分比进度条，可随时取消；取消或失败会自动清理残缺目录
  - **下载详情写入日志流**：下载开始、各阶段、进度里程碑（每 10%）、npm 详细输出、完成/失败原因都会写入 `opencode.log`，可在**日志页签**实时查看完整下载过程，无需停留在版本弹窗
- **切换**：确认后切换版本并自动重启服务；只有真正装好可执行程序的版本才会出现在“已安装/可切换”中，避免下载中的半成品目录被误判为已安装
- **删除**：删除已安装版本（不允许删除正在使用的版本）
- 版本列表缓存 10 分钟，可手动刷新

> **关于“显示已安装却启动不了 / 切换失败：缺少可执行文件”**：此前版本只要下载目录存在就算“已安装”，下载中断残留的空目录会被误判，导致界面显示版本号但启动时找不到可执行程序、切换时报缺少文件。现在统一以“可执行文件真实存在且可执行”作为唯一判定标准，并在下载失败/取消时清理残缺目录。

> **关于“下载全部失败 / 日志流没有进度”**：根因是飞牛 FPK 环境的 `PATH` 不含 npm —— 后端 `spawn('npm')` 直接 ENOENT 秒退，日志只剩“开始/失败”两行。参照 Opencode 控制台源码重构后，处理方式与 Opencode 一致：**FPK 启动脚本（`cmd/main`）把平台 node24 的 bin 目录（`/var/apps/nodejs_v24/target/bin`，自带 npm）注入 `PATH`**，后端直接调用 `npm install`，不再自举私有 npm。后端进程内另有兜底：探测到该目录存在但环境未注入时会自动补入 `PATH`。版本按 Opencode 方式隔离安装在 `var/server/<version>/`，进度按**真实已获取包数 + 阶段**推进（不编造百分比），npm 输出全程写入日志流；取消下载会终止整个 npm 进程组并清理安装目录与 npm 缓存；安装后真实执行可执行文件校验。镜像源 URL 统一去尾斜杠，四个源切换后均可正常拉取版本列表与下载。

> **版本号自动递增**：每次执行 `./build.sh` 会自动把版本号 patch +1（如 1.1.0 → 1.1.1），并同步更新 manifest、后端 `APP_VERSION`、README 与产物文件名，无需手动改版本号。

### 设置页（分组卡片）

- **加速设置**：HTTP 代理开关与地址；npm 镜像源（官方/npmmirror/腾讯云/华为云/阿里云/自定义）；测试地址与常用网站一键填入；连通性测试显示状态码、耗时、是否走代理
- **端口**：OpenCode 服务端口、控制台端口（校验不能相同）
- **运行环境**：Node 堆内存上限（MB，0=自动）
- **登录鉴权**：鉴权开关、访问密码、登录有效期（1-720 小时）
- 修改后需点击右上角“保存配置”，带端口/密码/内存/镜像源校验

### 日志页

- 通过 **SSE（`/api/logs/stream`）实时追加** OpenCode 运行日志
- 自动滚动开关、清空显示、一键导出

### 关于页

- 控制台版本、Node 版本、平台/架构、运行时长、端口信息
- 功能矩阵说明

## 目录结构

```text
opencode-console-fpk/
├── manifest                  # 应用元信息（v1.1.13）
├── health.json               # 健康检查
├── ICON.PNG / ICON_256.PNG   # 应用中心图标
├── cmd/                      # fnOS 生命周期脚本
│   ├── main                  # start / stop / status
│   ├── install_callback      # 初始化配置目录
│   └── ...
├── config/
│   ├── privilege             # run-as: package
│   └── resource              # data-share 声明
├── wizard/                   # 安装/配置/升级/卸载向导
└── app/                      # 安装后映射到 target/
    ├── bin/opencode-console  # Go 后端单二进制（前端已 embed）
    └── ui/                   # 桌面入口：直连（TCP 反代 → opencode UI）+ 网关（控制台 Vue UI）
var/                          # 数据目录（TRIM_PKGVAR）
    ├── config.json           # 控制台配置
    ├── console.log           # 控制台日志（[OpenCode] 前缀 + opencode 子进程输出透传）
    └── opencode_client/      # opencode 本体（2.2.5 起统一到这里）
        ├── opencode/         # HOME：.opencode / .local/share/opencode（会话库）/ .config/opencode
        └── server/           # 版本隔离目录（照 Opencode）
            ├── <version>/    # 每个版本独立 node_modules
            └── .bin/opencode # 稳定入口软链 → 当前选中版本
```

> 插件不再随包内置（2.2.6 起）：需要在控制台「插件」页上传插件包安装。
> 插件源码单独维护在 `workbuddy/opencode_console_plugin` 仓库。

## 构建

构建脚本使用飞牛官方 `fnpack` 生成 FPK；Go 后端源码在 `../opencode-console-go/backend`（含 embed 前端，需 Go 1.27+，沙箱路径 `/usr/local/go1.27/bin/go`）。若本机没有 fnpack，脚本会按当前平台自动下载到 `.tools/fnpack`。

```bash
cd opencode-console-fpk
chmod +x build.sh
./build.sh
```

输出：

```text
opencodeconsole.fpk                 # 通用包（platform=all，os_min_version=1.1.8）
opencodeconsole_1.1.13.fpk           # 同上，版本化副本
opencodeconsole_x86_1.1.13.fpk       # x86 兼容包（os_min_version=1.0.0）
opencodeconsole_arm_1.1.13.fpk       # ARM 兼容包（os_min_version=1.0.0）
```

> 每次执行 `build.sh` 都会先删除目录里所有历史 `*.fpk`（含旧版本号），只保留上面这 4 个本次生成的最新产物，不会积累历史包。

如果安装通用包失败，优先按 NAS 架构选择 `x86` 或 `arm` 兼容包。

FPK 是 `fnpack` 生成的 **gzip/tar 包**（内部含 `app.tgz`），不是普通 zip。

默认使用 `--nosign` 生成本地调试/手动安装用包。若已导入开发者证书：

```bash
FNPACK_SIGN=1 ./build.sh
```

## 安装

应用中心：飞牛 NAS → 应用中心 → 手动安装 → 选择 `opencodeconsole_1.1.13.fpk`。

CLI：

```bash
trim-cli app install-fpk opencodeconsole_1.1.13.fpk --volume-id 2 --dry-run --yes
trim-cli app install-fpk opencodeconsole_1.1.13.fpk --volume-id 2 --yes
```

## 安装向导参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| OpenCode 服务端口 | `4096` | OpenCode server 监听端口 |
| OpenCode Web 访问密码 | `opencode-console` | 请安装后改为强密码 |
| 默认 npm 镜像源 | npmmirror | 下载 OpenCode 版本使用 |
| 自定义镜像源 | 空 | 选择“自定义”时生效 |
| 代理服务器 | 空 | 例如 `http://127.0.0.1:7890` |
| 允许普通用户访问 | 否 | 默认仅管理员可见 |

## 访问方式

- 直接 IP：`http://NAS_IP:8099/`
- 飞牛统一网关：`/app/opencodeconsole`（经 `opencodeconsole.sock` 转发）
- OpenCode 自带 Web UI：概览页“进入 Web UI”按钮按当前端口打开（OpenCode 服务监听 `127.0.0.1:<端口>`；从外部浏览器访问需保证NAS IP 可达该端口或用网关/反代）

## 运行机制

- 控制台端口：`8099`；OpenCode 端口：默认 `4096`（向导可配）
- PID：`var/console.pid`、`var/proxy.pid`、`var/opencode.pid`
- 日志：`var/console.log`、`var/proxy.log`、`var/opencode.log`
- 配置：`var/config.json`；版本：`var/server/<version>`，稳定入口 `var/server/.bin/opencode` 为软链（兼容旧 `app/versions`）
- SSE 事件流：状态 `/api/opencode/stream`（3 秒推送），日志 `/api/logs/stream`（增量推送）
- 版本下载：`npm install --prefix <版本目录> @opencode/cli@<version> --registry <镜像源> --fetch-timeout=5000 --fetch-retries=0 --loglevel=http`（照 Opencode；npm 来自平台 node24，由启动脚本注入 PATH）

## API 一览

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/health` | 健康检查 |
| GET | `/api/status` | 控制台与 OpenCode 状态、资源、版本、任务 |
| GET/POST | `/api/settings` | 读取/保存配置（带校验） |
| GET/POST | `/api/config` | 兼容旧版的配置读写 |
| GET | `/api/opencode/stream` | 状态 SSE（`event: status` / `event: jobs`） |
| GET | `/api/logs/stream` | 日志 SSE（`event: log`） |
| GET | `/api/logs` | 读取日志尾部 |
| GET | `/api/logs/download` | 导出日志 |
| POST | `/api/opencode/start\|stop\|restart` | 生命周期控制 |
| GET | `/api/opencode/status\|busy` | 状态/忙查询（Opencode 风格别名） |
| GET | `/api/versions?refresh=1` | 可安装版本列表 |
| POST | `/api/version/download\|cancel\|switch\|delete` | 版本下载/取消/切换/删除（任务状态在 `/api/status` 的 `jobs` 与 SSE `jobs` 事件中） |
| POST | `/api/test` | 测试地址连通性 |
| GET | `/api/about` | 关于信息 |

## 安全说明

- 应用以 `run-as: package` 运行；控制台默认只监听 `127.0.0.1:8099`
- 桌面入口默认 `allUsers: false`，仅管理员可见
- 设置页可开启登录鉴权（面向端口直连访问；网关访问由 fnOS 登录态保护）
- 安装后请立即修改 OpenCode Web 访问密码；公网暴露建议走 fnOS 网关或 HTTPS 反代

## 已知限制

1. 仅管理 OpenCode v2（npm 包 `@opencode/cli`）。
2. 首次使用需先在版本弹窗下载 OpenCode；FPK 不内嵌二进制。
3. 当前包由官方 `fnpack 1.3.3 --nosign` 生成，可手动安装；上架需导入证书后 `FNPACK_SIGN=1` 重打包。
4. 下载版本需 NAS 能访问所选镜像源；代理设置会传递给 npm。
5. `platform=all` 需 fnOS 1.1.8+；旧系统可把 manifest 的 `platform` 改为 `x86`/`arm`。
6. 卸载默认保留 `var` 数据，如需彻底清理请手动删除应用数据。

## 本地冒烟测试（v1.1.13）

已验证：

- 全部 JS 语法检查通过
- `/health`、`/api/status`、`/api/settings`、`/api/about`、`/api/logs` 返回正常
- `/api/opencode/stream`、`/api/logs/stream` SSE 流正常推送
- `/api/versions` 从 npmmirror 成功拉取真实版本列表（如 2.3.2）
- `/api/settings` 配置保存与镜像源 key 归一化正确（npmmirror 显示不再误标为阿里云）
- 浅色/深色主题与侧边栏布局经无头浏览器截图确认渲染正常
- 官方 `fnpack --nosign` 构建成功，产物为 gzip/tar 格式 FPK
