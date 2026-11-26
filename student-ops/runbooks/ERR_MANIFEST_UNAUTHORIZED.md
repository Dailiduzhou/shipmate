# ERR_MANIFEST_UNAUTHORIZED — 发布清单授权核验失败

> 域：Deployer ｜ 级别：P1_HIGH ｜ 退出码 `3`；未拉取镜像、未执行迁移
> 手册路径：`student-ops/runbooks/ERR_MANIFEST_UNAUTHORIZED.md`

## 一、现象判定

- Deployer 在五项核验（宿主策略 / 时效 / 审批链 / `ops_commit` 绑定 / 单调序号）任一不符时拒绝该清单
- 常见原因：来源仓或 workflow 不符、`approve-production` 未成功、绑定字段被改、`expires_at` 过期、`generation` 不单调、同 `release_id` 异哈希
- 线上槽位与路由零变更，该 `release_id` 未被隔离（下轮仍会重新核验）

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_MANIFEST_UNAUTHORIZED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_MANIFEST_UNAUTHORIZED")'
# 清单资产与当前记账
gh release list --repo owner/student-ops --limit 5
sudo cat /var/lib/student-deployer/state.json | jq '{last_polled_release_id,active_generation,last_etag}'
gh api repos/owner/student-ops/actions/runs/<approval_run_id>/jobs --jq '.jobs[] | {name,status,conclusion}'
```

## 三、恢复步骤

1. 按 `deploy-events.jsonl` 的 message 定位具体是哪一项核验失败
2. 审批链 / 绑定类：在 `student-ops` 走新的 `requests/prod.json` + 独立审批重新签发，不复用旧清单
3. 过期类：先确认 `timedatectl` 时钟同步，再重新审批签发
4. 修复后观察下一轮 Timer 的核验结果，不手工改 `state.json`

## 四、禁止操作

- 禁止手工改清单字段后重新上传（会破坏 `ops_commit` 绑定语义）
- 禁止为跳过核验而手工 `docker pull` / `compose up`
- 禁止修改 `host-policy.json` 去迎合一份不该发布的清单
