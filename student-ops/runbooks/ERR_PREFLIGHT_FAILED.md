# ERR_PREFLIGHT_FAILED — 部署预检失败（端口 / 磁盘）

> 域：Deployer ｜ 级别：P2_WARN ｜ 退出码 `9`；未触碰在线容器
> 手册路径：`student-ops/runbooks/ERR_PREFLIGHT_FAILED.md`
> 镜像摘要拉取失败已独立为 `ERR_IMAGE_PULL_FAILED`（同退出码 `9`），见 [`ERR_IMAGE_PULL_FAILED.md`](./ERR_IMAGE_PULL_FAILED.md)。

## 一、现象判定

- 非活跃槽位端口被占用、磁盘 / Inode 余量不足
- Deployer 在拉起候选前止损，线上零变更
- `deploy-events.jsonl` 记录 `preflight_check` 失败

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_PREFLIGHT_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_PREFLIGHT_FAILED")'
sudo ss -ltnp | grep -E ':1808[01]' || echo "slot ports free"
df -h /; df -i /
sudo docker images --digests | grep -m3 student-app
```

## 三、恢复步骤

1. 端口占用：确认是否为上一轮残留容器（按 `deployer status` 判断），只清理非活跃槽位残留
2. 磁盘 / Inode：按保留策略清理旧镜像与日志（保留 `active` / `previous`），或扩容后重试
3. 处理后等待下一轮 Timer 重试同一清单

## 四、禁止操作

- 禁止清理 `active` / `previous` 正在使用的镜像
- 禁止为腾磁盘删 `journal.json` / `state.json`
- 禁止把端口改写进模板绕过 `18080/18081` 契约
