# Node.js 无状态服务入门

[完整服务](server.js) 只用 Node.js 22+ 标准库。[练习版](raw-beginner/server.js) 只提供首页，适合练习发现缺口和审查 Agent 的改造 PR。

## 本地运行

在同舟根目录启动，跳过依赖安装。

```bash
set -euo pipefail
node examples/node-starter/server.js
```

在浏览器访问本机服务，端口由 `PORT` 指定，默认值见 [Dockerfile](Dockerfile)。首页显示应用名，`/livez` 返回 `ok`，`/readyz` 返回 `ready`，`/version` 显示 `APP_ID`、`SOURCE_SHA` 和 `BUILD_ID`。按 Ctrl+C 后，`/readyz` 立即返回 HTTP 503 和 `draining`，默认 2 秒后关闭服务。可用 `DRAIN_SECONDS` 调整等待时间。

## 检查练习版

按[快速上手](../../README.md)安装 CLI，设置 `APP_REPO` 和 `OPS_REPO`。从同舟根目录运行以下命令，只扫描本地文件并生成模板。

```bash
set -euo pipefail
shipmate init --dir examples/node-starter/raw-beginner \
  --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --profile web-stateless --mode solo
```

检查结果应列出 7 个缺口，分别是 `Dockerfile`、`.dockerignore`、非 root 用户、`/livez`、`/readyz`、`/version` 和 SIGTERM 排空。改用 `--dir examples/node-starter` 对照完整实现。

练习改造时，把 `raw-beginner/server.js` 和本目录的 `package.json` 放在应用仓根目录并推送。配置 GitHub 令牌后，给上面的命令加上 `--apply` 创建双仓接入 PR。合并后按 `shipmate-init/NEXT_STEPS.md` 绑定工作流和宿主策略。若运维仓首次添加 `release.yaml`，合并后用 `--resolve-github` 替换 `--apply`，提交更新后的 `host-policy.json`。

## 准备离线构建

在同舟根目录从 Dockerfile 读取固定摘要，生成与 `NODE_IMAGE` 对应的 OCI 清单。

```bash
set -euo pipefail
digest=$(sed -n 's/^ARG NODE_IMAGE=.*@//p' examples/node-starter/Dockerfile)
python3 scripts/generate-oci-spec.py --reference node --image "node@$digest" --out node-oci.json
```

本示例没有第三方包。加入依赖后，在含有 v2 或 v3 锁文件的应用仓根目录生成 npm 清单。

```bash
set -euo pipefail
shipmate preload --ecosystem npm --input package-lock.json --out npm-preload.json
```

将 `node-oci.json` 和可选的 `npm-preload.json` 放入宿主的 `buildexecd` 配置目录。依赖清单须由服务用户持有，权限为 `0600`。按 CLI 输出将包源加入 `EGRESS_ALLOW_HOSTS`，重启 `buildexecd`。构建器校验包摘要后通过 `NPM_TARBALL_DIR` 提供离线安装包。

## 提交改造并发布

配置 Agent 连接后运行 `shipmate doctor`。以下命令针对应用仓的 `main` 分支发起任务。

```bash
set -euo pipefail
shipmate deploy --app-repo "$APP_REPO" --preset web-generic \
  --title "补齐非 root 容器、健康检查、版本接口和 SIGTERM 排空"
```

审查并合并改造 PR。若应用仓已采用完整示例，跳过改造。等 `main` 上的 `image-publish.yaml` 成功后，先预览，核对镜像摘要、源码版本和迁移目标 0，再发布。

```bash
set -euo pipefail
shipmate release --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --mode solo --dry-run
shipmate release --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --mode solo
```

输入 `DEPLOY` 确认合并运维 PR。在宿主上用 `shipmate status` 查看当前槽位和健康状态。
