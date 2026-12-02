# ERR_IMAGE_PULL_FAILED — 目标镜像摘要拉取失败

> 域：Deployer ｜ 级别：P2_WARN ｜ 退出码 `9`；未触碰在线容器
> 手册路径：`student-ops/runbooks/ERR_IMAGE_PULL_FAILED.md`

## 一、现象判定

- `docker pull <image>@sha256:...` 失败（registry 不可达、超时或鉴权失败）
- `deploy-events.jsonl` 的 `step=pull_image` 记录 `failure`，`err_code=ERR_IMAGE_PULL_FAILED`
- 尚未进入迁移或候选槽位启动阶段，线上零变更

## 二、只读诊断

```bash
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_IMAGE_PULL_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_IMAGE_PULL_FAILED")'
sudo docker images --digests | grep -m3 student-app
```

## 三、恢复步骤

1. 确认 GHCR 可达、凭据有效，并核对 manifest 中的镜像 digest 拼写
2. 必要时在宿主预拉取 `docker pull <image>@sha256:...`
3. 处理后等待下一轮 Timer 重试同一清单

## 四、禁止操作

- 禁止手工启动未拉取成功的候选槽位
- 禁止修改 `journal.json` / `state.json` 绕过拉取失败
