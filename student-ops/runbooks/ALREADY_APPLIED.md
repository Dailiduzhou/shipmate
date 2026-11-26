# ALREADY_APPLIED — 幂等命中（当前清单已生效）

> 域：Deployer ｜ 级别：无（正常态） ｜ 退出码 `0`，零副作用
> 手册路径：`student-ops/runbooks/ALREADY_APPLIED.md`

## 一、现象判定

- Deployer 收到与当前生效版本相同的 `release_id`，且规范化 `manifest_hash` 一致；
- 仅重跑健康核验（容器在位、`/readyz`、路由指向正确槽位）后返回退出码 `0`；
- 不拉镜像、不跑迁移、不重载 Caddy，`state.json` 的 `generation` 与启动时间均不变。

## 二、只读诊断

```bash
sudo tail -n 10 /var/lib/student-deployer/deploy-events.jsonl | jq -c '{step,status,err_code,message}'
sudo cat /var/lib/student-deployer/state.json | jq '{active_release_id,active_generation,active_image}'
sudo readlink -f /etc/caddy/Caddyfile && grep -n 'reverse_proxy' /etc/caddy/Caddyfile
sudo docker inspect --format '{{.Name}} {{.Created}} {{.Config.Image}}' $(sudo docker ps -q) 2>/dev/null
```

## 三、恢复步骤

1. 无常驻动作：幂等命中即正常态，无需处置；
2. 若「应发布新版本却持续命中 `ALREADY_APPLIED`」，核对 `student-ops` 是否已签发新的
   `generation` 与 `requests/prod.json`（未签发则 Deployer 侧无新清单可拉）；
3. 若同 `release_id` 但内容不同（哈希不一致），Deployer 会改报
   `ERR_MANIFEST_UNAUTHORIZED`，按该手册处置。

## 四、禁止操作

- 禁止为此重载 Caddy 或重启容器（会制造无意义的中断窗口）；
- 禁止手工改 `state.json` 的 `generation` 来"触发"重发。
