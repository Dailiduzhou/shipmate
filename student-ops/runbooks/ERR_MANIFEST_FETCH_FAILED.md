# ERR_MANIFEST_FETCH_FAILED — 发布清单拉取失败

> 域：Deployer ｜ 级别：P2_WARN ｜ 退出码 `12`；本轮跳过
> 手册路径：`student-ops/runbooks/ERR_MANIFEST_FETCH_FAILED.md`

## 一、现象判定

- GitHub Release 资产拉取失败（抖动退避重试后仍失败）：网络、权限或 API 限流
- 本轮不改变任何线上状态，Timer 下轮重试
- 持续发生需检查 token 权限与网络出口

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_MANIFEST_FETCH_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_MANIFEST_FETCH_FAILED")'
curl -s -o /dev/null -w 'api=%{http_code}\n' --max-time 15 https://api.github.com/
gh api rate_limit --jq '.rate | {limit,remaining,reset}'
systemctl status student-deployer.timer --no-pager | head -6
```

## 三、恢复步骤

1. 确认 GitHub API 可达、token 未过期且未被限流
2. 修网络出口或补权限后等待下一轮 Timer
3. 长期不可达时核对 F09 边界：发布 / 回滚 / 告警必须仍可用

## 四、禁止操作

- 禁止把清单资产手工塞给 Deployer 绕过来源核验
- 禁止关闭 ETag 条件请求与退避重试
