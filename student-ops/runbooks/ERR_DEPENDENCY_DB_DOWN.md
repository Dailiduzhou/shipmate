# ERR_DEPENDENCY_DB_DOWN — 共享 PostgreSQL 整体不可达

> 域：Deployer ｜ 级别：P0_CRITICAL ｜ 退出码 `4`；禁止盲目来回切流
> 手册路径：`student-ops/runbooks/ERR_DEPENDENCY_DB_DOWN.md`

## 一、现象判定

- 预检或观察窗口判定共享 PostgreSQL 整体不可达（`/readyz` 503 且连接不可达）
- 新旧槽位可能同时异常；Deployer 不会反复自动切流
- `deploy-events.jsonl` 记录 `ERR_DEPENDENCY_DB_DOWN`

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_DEPENDENCY_DB_DOWN")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_DEPENDENCY_DB_DOWN")'
PG_CID="$(sudo docker ps --filter network=student-app-db --format '{{.ID}} {{.Image}}' | awk '$2 ~ /postgres/ {print $1; exit}')"
sudo docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$PG_CID"
sudo docker logs --tail 60 "$PG_CID"
curl -s -o /dev/null -w 'blue=%{http_code}\n' http://127.0.0.1:18080/readyz
curl -s -o /dev/null -w 'green=%{http_code}\n' http://127.0.0.1:18081/readyz
```

## 三、恢复步骤

1. 先恢复数据库（磁盘 / 内存 / OOM / 数据目录），期间保持现有路由不动
2. 数据库恢复后执行 `deployer reconcile` 收敛 WAL，再 `deployer status` 确认槽位与路由一致
3. 若库已损坏：先在空白实例跑 `/opt/student-app/scripts/restore-verify.sh` 复核备份可用性，再决定恢复方案
4. 核对 `active` / `previous` 两版镜像仍可用后，恢复 Timer

## 四、禁止操作

- 禁止在数据库不可达期间反复手动切流（会造成不可判定状态）
- 禁止手工清 `ManualRequired` 绕过冻结
- 禁止在库未就绪时重跑 `expand` 迁移
