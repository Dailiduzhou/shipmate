# Python 无状态服务入门

完整示例使用 Python 3.12 标准库。想练习让 Agent 补齐容器和探针时，使用只有首页的 [raw-beginner](raw-beginner/app.py)。

## 本地试跑

在同舟项目根目录启动服务。

```bash
set -euo pipefail
python3 examples/python-starter/app.py
```

在另一个终端检查首页、存活、就绪和版本信息。

```bash
set -euo pipefail
for path in / /livez /readyz /version; do
  curl -fsS "http://127.0.0.1:8080$path"
  echo
done
```

按 Ctrl+C 后，服务立即将 `/readyz` 切到 503，默认等待 2 秒再退出。用 `PORT` 和 `DRAIN_SECONDS` 调整端口和排空时间。

## 检查并改造入门项目

准备两个有 main 分支的 GitHub 仓库。将 `raw-beginner/app.py` 放到应用仓根目录并推送，运维仓单独保存发布策略。下面的命令仍从同舟项目根目录执行，先替换仓库名。

```bash
set -euo pipefail
go build -o shipmate ./cmd/shipmate
export PATH="$PWD:$PATH"
export APP_REPO=your-org/python-starter OPS_REPO=your-org/python-ops
shipmate doctor
shipmate init --dir examples/python-starter/raw-beginner \
  --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --profile web-stateless --mode solo
```

检查清单会标出缺失项。把 `--dir` 改为 `examples/python-starter` 可对照完整实现。按生成的 `shipmate-init/NEXT_STEPS.md` 配置双仓工作流、真实 ID、宿主策略和部署器。用 `GITHUB_TOKEN` 或 `--token-file` 提供 GitHub 凭据，设置 `SHIPMATE_RUNTIME_URL` 和 `SHIPMATE_RUNTIME_API_KEY_FILE`，再运行一次 `shipmate doctor`。

```bash
set -euo pipefail
shipmate deploy --app-repo "$APP_REPO" --preset web-generic \
  --title "添加 Dockerfile、非 root 用户、健康检查、版本接口和 SIGTERM 排空"
```

`deploy` 针对 GitHub 上的应用仓提交改造 PR。审查并合并 PR，等待 main 上的 `image-publish.yaml` 成功。如果应用仓已采用完整示例，可直接使用成功的构建。

## 发布与回滚

```bash
set -euo pipefail
shipmate release --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --mode solo --dry-run
shipmate release --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --mode solo
```

核对镜像摘要、源码 SHA 和迁移目标 0，输入 `DEPLOY` 合并运维 PR。团队项目在初始化和发布时都用 `--mode team`，由独立审查人合并运维 PR，再批准 `production` 环境。

部署器拉取发布清单后，在生产机执行 `shipmate status`。需要回到上一版时，运行 `shipmate rollback`，核对目标后输入 `ROLLBACK`。
