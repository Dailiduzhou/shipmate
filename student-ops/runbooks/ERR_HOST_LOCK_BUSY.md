# ERR_HOST_LOCK_BUSY — 主机排他锁超时

> 域：Deployer ｜ 级别：P2_WARN ｜ 退出码 `13`；不并发写 WAL
> 手册路径：`student-ops/runbooks/ERR_HOST_LOCK_BUSY.md`

## 一、现象判定

- `/var/lock/student-deployer.lock` 在等待窗口内未获取成功
- 可能有手工命令正在执行，或上一进程异常退出后锁未释放
- 本轮直接退出，未产生任何副作用

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_HOST_LOCK_BUSY")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_HOST_LOCK_BUSY")'
sudo fuser -v /var/lock/student-deployer.lock 2>&1 || echo "no holder"
systemctl status student-deployer.timer --no-pager | head -8
sudo tail -n 10 /var/lib/student-deployer/deploy-events.jsonl
```

## 三、恢复步骤

1. 确认持锁进程是否仍在正常推进（观察其 `deploy-events.jsonl` 进展）
2. 若为卡死进程：先收集诊断（栈、日志），按运维流程终止；不要同时再起第二个 deploy
3. 终止后执行 `deployer reconcile` 收敛，再用 `deployer status` 复核
4. 若频繁发生，调整 Timer 周期或规范手工操作窗口

## 四、禁止操作

- 禁止强删锁文件解锁
- 禁止同时运行两个 `deployer apply`
