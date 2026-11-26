# ERR_TLS_CERT_EXPIRING — TLS 证书临期（<14 天）

> 域：Notifier/告警 ｜ 级别：P2_WARN ｜ 不改动线上路由
> 手册路径：`student-ops/runbooks/ERR_TLS_CERT_EXPIRING.md`

## 一、现象判定

- 对外证书有效期不足 14 天
- 到期后外部入口不可用（`tls_mode=auto` 由 Caddy 自动续期，`internal` 档需人工更换）
- 仅告警，不触发切流

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_TLS_CERT_EXPIRING")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_TLS_CERT_EXPIRING")'
echo | openssl s_client -servername <domain> -connect <domain>:443 2>/dev/null | openssl x509 -noout -dates
sudo journalctl -u caddy -n 40 --no-pager | grep -i -E 'certificate|acme|renew' || true
```

## 三、恢复步骤

1. `auto` 档：确认 Caddy ACME 可出网（80/443）并检查续期日志
2. `internal` 档：按运维流程更换证书并 `caddy reload`
3. 更换后复验外部入口证书链与到期时间

## 四、禁止操作

- 禁止关闭证书到期检查
- 禁止长期使用自签证书对外提供服务
