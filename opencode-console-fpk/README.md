# FPK 外壳

飞牛（fnOS）应用包的外壳文件。控制台本体在 [`../opencode-console-go`](../opencode-console-go)，
构建脚本在 [`../tools`](../tools)，整体说明见仓库根 [`README.md`](../README.md)。

## 目录内容

| 路径 | 说明 |
| --- | --- |
| `manifest` | 应用元数据（版本、显示名、端口、入口、changelog）。`version` 由发布流程手工维护。 |
| `ICON.PNG` / `ICON_256.PNG` | 应用中心图标，64×64 与 256×256，RGB 不透明。 |
| `app/bin/opencode-console` | 构建产物：Linux 静态二进制（含内嵌前端），由 `tools/build.py` 交叉编译覆盖。 |
| `app/bin/opencode` | 版本 shim：按 `config.json` 的选中版本转发到 `var/server/<version>/node_modules/.bin/opencode`。 |
| `app/ui/config` | 桌面入口；由 `tools/sync_ui_config.py` 按 `manifest` 的 `appname` 生成，不要手改入口 ID / URL / socket 这些派生字段。 |
| `app/ui/images/` | 入口图标（`icon-{0}.png` 由平台按 64/256 替换）。 |
| `config/privilege` | 以 `package` 身份运行，专用用户名/组名 `opencodeconsole`。 |
| `config/resource` | `api-scope`（目录授权所需的文件 API）与共享目录名（由 `tools/sync_ui_config.py` 跟随 `appname` 生成）。 |
| `cmd/main` | 启动/停止/状态脚本：注入平台 node 到 `PATH`、清理孤儿 opencode、轮询 `/health`。 |
| `cmd/*_callback`、`cmd/*_init` | 安装/升级/卸载/配置回调。 |
| `wizard/uninstall`、`wizard/upgrade` | 卸载与升级向导（`wizard/install` 已移除：应用中心不接受零步骤向导）。 |
| `health.json` | 健康检查声明，指向 `/health`，启动超时 120 秒。 |

## 打包

```bash
# 全流程：前端构建 → 内嵌 → 交叉编译 → 打包（需要 Go 1.27+、Node 22.12+、Python 3.9+）
python tools/build.py --out-dir dist-fpk

# 只重新打包（前端与二进制都已就绪）
python tools/build_fpk.py --platform x86 --out-dir dist-fpk
```

产物为 `opencodeconsole_<arch>_<version>.fpk`，对外只发布 `arch=x86`。`--platform arm`
仍可用于自行构建，但项目不做 ARM 适配与验证。
包是 gzip 压缩的 tar，内部含 `app.tgz`，不是 zip；打包过程固定 mtime 与 gzip 头，
同样的输入会得到逐字节相同的产物。

## 安装

应用中心 → 手动安装 → 选择 fpk。安装后：

- 控制台：`http://<NAS_IP>:8099/`，或飞牛网关入口 `/app/opencodeconsole`
- opencode 页面：控制台内「进入」按钮，或 `/app/opencodeconsole/opencode/`
- 首次使用需在「概览 → 部署版本」下载一个 opencode 版本并切换

## 约定

- 控制台端口 `8099`（`service_port`），opencode 端口默认 `14567`。
- 数据目录 `/var/apps/fun.baozai.oc/var`：`config.json`、`console.log`、`server/<version>/`。
- 默认工作目录是共享目录下的 `fun.baozai.oc/workspace`，可在「目录」页修改。
- 卸载向导三选项：保留数据 / 删除全部数据 / 仅保留备份包。
