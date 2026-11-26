# ERR_MIGRATION_FAILED — 迁移容器以未知退出码失败

> 域：Deployer ｜ 级别：`P1_HIGH` 必达 ｜ 退出码 `11`（`41–44` 之外的失败）
> 手册路径：`student-ops/runbooks/ERR_MIGRATION_FAILED.md`

## 一、现象判定

- 一次性 `app_migrator` 容器退出码不在 `41–44` 之内（如 `125` 容器无法启动、`137` OOM、
  `1` 容器入口报错），Deployer 归类为 `ERR_MIGRATION_FAILED`；
- 该 `release_id` 被隔离，候选槽位不拉起，Caddy 仍指向旧槽位；
- 与 `41–44` 不同：本次失败**不代表迁移语义错误**，通常为宿主/镜像/资源层问题。

## 二、只读诊断

```bash
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl \
  | jq -c 'select(.err_code == "ERR_MIGRATION_FAILED") | {timestamp, message}'
# 迁移容器是否残留（正常应为空；存在需按残留清理）
sudo docker ps -a --filter name=migrat --format '{{.ID}} {{.Status}} {{.Image}}'
# 镜像能否拉取与执行（不触碰生产库）
sudo docker image inspect <image>@sha256:<digest> --format '{{.Id}}' || echo "image missing"
# 宿主资源
df -h /; df -i /; free -m
```

## 三、恢复步骤

1. 按退出码定位类别：`125/126/127` 入口或参数问题（模板/镜像）；`137` 内存不足；
   其他非零按容器日志逐条核对；
2. 镜像类问题：确认 `@sha256:digest` 与 `candidate.json` 一致后重新拉取；仍失败则回到
   `student-app` 重新构建，不复用失败版本；
3. 资源类问题：先按 `ERR_HOST_DISK_USAGE_HIGH` / `ERR_CONTAINER_OOM` 手册处理宿主；
4. 处理完成后等待下一轮 Timer 重试；该 `release_id` 已在隔离列表内，需由新审批的新
   `generation` 才重新推进。

## 四、禁止操作

- 禁止手工 `docker run` 迁移镜像连生产库（绕过一次性容器与审计）；
- 禁止把 `41–44` 之外的退出码人工改写成成功；
- 禁止在迁移容器残留未清理时重试（会叠加锁与临时对象）。
