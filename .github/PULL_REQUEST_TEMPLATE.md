## 改动内容

<!-- 一句话说明这个 PR 做了什么、为什么 -->

## 关联 issue

<!-- Fixes #123 -->

## 自测

- [ ] `cd opencode-console-go/frontend && npm run typecheck`
- [ ] `npm run lint`
- [ ] `npm test`
- [ ] `cd opencode-console-go/backend && go vet ./... && GOOS=linux go build ./...`
- [ ] 涉及打包时跑过 `python3 tools/build.py --arch x86`，并安装到飞牛设备验证

## 发布相关

- [ ] 用户可见的改动已在 `docs/修改记录.md` 增加条目
- [ ] 需要发版时，`opencode-console-fpk/manifest` 的 `version` 已更新；仅 `b` 变化时在 `changelog` 前加一条汇总
- [ ] 没有提交构建产物（`dist/`、`backend/embed/` 下的前端文件、`app/bin/opencode-console`、`*.fpk`）
