# 贡献指南

感谢愿意改进 OpenCode 控制台。先说明一点：这个项目直接管理宿主机上的 opencode 进程与目录，
改动会同时影响「控制台界面」和「用户 NAS 上的数据」，所以请优先保证可复现、可回退。

## 开发环境

| 工具 | 版本 |
| --- | --- |
| Go | 1.27+ |
| Node.js | 22.12+ |
| Python | 3.9+（仅打包用） |

前端依赖用 `npm ci` 安装（仓库带 `package-lock.json`，不要提交 `node_modules/`）。
Go 后端没有 CGO 依赖，可在任意平台交叉编译到 `linux/amd64`（对外只发布 x86 包；
`linux/arm64` 仍可自行编译，但项目不做 ARM 适配与验证）。

## 常用命令

标准入口是根目录的 `Makefile`：

```bash
make                  # 构建 x86 包（唯一对外发布的架构）
make test             # 前端测试 + 后端测试（后端只在 Linux 上真跑）
make check            # go vet + typecheck + lint + test
make release V=1.1.0  # 校验 manifest 版本一致 → check → 构建
make clean            # 清产物（不动 node_modules）
```

没有 `make` 时直接调实现：

```bash
# 前端
cd opencode-console-go/frontend
npm ci
npm run dev        # Vite 热更新
npm run typecheck
npm run lint
npm test

# 后端（只能交叉编译验证；backend 用了 syscall.Kill / Setpgid / Statfs，
# Windows/macOS 上直接 go build / go test 都会失败，且没有 build tag 隔离）
cd opencode-console-go/backend
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
# go test 必须在 Linux 上跑：cd backend && go test ./...

# 完整打包（前端 → 后端 → FPK）
python3 tools/build.py --arch x86
```

`tools/build.py` 会自己完成 `npm ci`（首次）、`npm run build`、把 `dist` 拷进
`backend/embed`、交叉编译并调用 `tools/build_fpk.py`。只改后端时加 `--skip-frontend`，
只改打包脚本时加 `--skip-backend`。

## 目录约定

- `opencode-console-go/backend/`：Go 后端。新增 HTTP 路由时同时更新 `admin.go` 的路由表与前端 `serverapi/index.ts`。
- `opencode-console-go/frontend/`：Vue 3 + TypeScript。组件放 `src/components/`，页面放 `src/views/`，状态放 `src/stores/`。
- `opencode-console-fpk/`：FPK 外壳。`manifest` 是版本与元信息的唯一来源；生命周期脚本在 `cmd/`。
- `Makefile`：唯一构建入口；`tools/`：构建与打包实现。打包必须可复现（固定 mtime、gzip mtime=0），不要引入当前时间。
- `AGENTS.md`：模块职责、改功能时的同步清单与踩坑。改动了跨文件契约（路由、类型、文案）时顺手更新它。
- `docs/修改记录.md`：用户可见的改动都要有记录；`docs/开发踩坑记录.md` 记录排查结论，避免重复踩坑。

## 代码风格

- TypeScript / Vue：2 空格缩进，单引号，不使用分号结尾（与现有文件保持一致）；组件内注释解释「为什么」，不要复述代码。
- Go：`gofmt` 默认风格（tab 缩进）；错误信息用中文时保持与现有 `uiErr` 一致的措辞。
- 用户可见文案必须同时提供中英文：中文键在 `useI18n.ts` 的中文段，英文键在英文段，键名相同。
- 不要在前端硬编码端口、路径或版本号；从 `settings` / `runtime` / `manifest` 读取。

## 分支

- `dev`：日常开发都在这里提交，改动先推 `dev`；
- `main`：只接收从 `dev` 合并进来的、准备发版的代码。合并到 `main` 时才构建安装包、
  打 tag、发 Release（见「发布流程」）。

不要直接在 `main` 上提交功能改动；需要热修的紧急问题时，从 `main` 拉分支、修完合回
`main` 与 `dev` 两条线。

## 提交与 PR

提交信息用「版本号: 摘要」的形式（`feat:` / `fix:` / `docs:` / `chore:` 前缀也可），例如：

```
1.0.1: 修复中继模式下首帧被缓冲导致会话迟迟不出结果
feat: 新增按架构分包的构建产物
docs: 补充 GitHub 发布流程
```

PR 请填写模板里的自测项，并确认：

1. 没有提交构建产物（`dist/`、`backend/embed/` 下的前端文件、`app/bin/opencode-console`、`*.fpk`）；
2. 用户可见改动已写入 `docs/修改记录.md`；
3. 涉及发布时已更新 `manifest` 的 `version` 与 `changelog`（`changelog` 只保留最近几个版本，保持简洁）。

提交 PR 即视为同意以 [GPL-3.0](./LICENSE) 授权你的贡献。

## 发布流程

发版动作只在把 `dev` 合并到 `main` 时做，日常在 `dev` 上开发不需要改版本号。

1. 更新 `manifest`：`version`、`changelog`；
2. 更新 `docs/修改记录.md`（版本小节 + 底部对照表）；
3. `make`（或 `python3 tools/build.py`，只出 x86 包）；
4. 在飞牛设备上安装验证：打开控制台、下载/切换 opencode、发一条消息、卸载重装；
5. 把 `dev` 合并到 `main` 并推送，打 tag（`v<version>`）推送；
6. 在 GitHub 上创建并发布该 Release；Release 发布后工作流会自动构建 x86 包并作为附件上传。
   tag 必须与 `manifest` 的 `version` 完全一致，否则工作流会直接失败。
