# 接手说明（Handoff）

面向第一次接手本项目的人：当前状态、环境拓扑、怎么验证、哪里有坑。
历史过程记录见 [`docs/archive/handoff-20261126.md`](archive/handoff-20261126.md)，
验收结论见 [`docs/acceptance-report.md`](acceptance-report.md)。

## 一、当前状态（2026-12-02）

| 项 | 值 |
| --- | --- |
| 生产 | 单台 Linux 云主机，蓝绿双槽位，容器化 |
| 当前发布 | `active_generation` 60 / `active_slot` green / `manual_required` false |
| 健康入口 | `GET /readyz` 200、`GET /version` 返回 `app_id/source_sha/build_id` |
| 验收 | 22 套用例全部通过（244 条 checks）；阶段六隔离改造后重跑 20 轮 20 次一次成功（改造前一轮 19/20）；阶段七空白主机可复现 |

## 二、环境拓扑

```
GitHub（student-app 应用仓 / student-ops 运维仓）
   │  CI 构建 → GHCR 推镜像 → ops 仓写 requests/prod.json（含 release manifest）
   ▼
部署主机
   ├─ student-deployer（定时轮询）：五项核验 → 备份门禁 → 迁移 → 候选槽 → 观察窗 → 切流
   ├─ Caddy：生产 admin localhost:2019 / 监听 :80，upstream 指向活跃槽位回环端口
   ├─ 槽位：blue 18080 / green 18081，compose 工程名 student-app-<slot>
   ├─ PostgreSQL 16 容器：生产库 student_app
   └─ student-buildexecd：沙箱守护（独立 UID buildexecd + namespaces + 白名单 egress）
```

验收侧与生产侧**运行时隔离**（`dc9a0a4` / `109665d`）：

| 维度 | 生产 | 验收默认 |
| --- | --- | --- |
| compose 前缀 | `student-app-` | `acc-` |
| 槽位端口 | 18080 / 18081 | 28080 / 28081 |
| 数据库 | `student_app` | `student_app_acc` |
| DB 网络 | `student-app-db` | `acc-student-app-db` |
| Caddy admin / 监听 | `localhost:2019` / `:80` | `localhost:2099` / `:19080` |

## 三、怎么跑验收

```bash
# 离线门禁（不需要网络、docker、云主机）
make self-check

# 单套用例（示例）
python3 -B tests/acceptance/run.py --suite sec --case SEC07 --out <输出目录>

# 环境前提探测
bash scripts/preflight.sh
```

验收环境的宿主前提见 [`docs/host-provisioning.md`](host-provisioning.md) 第 12 节
（buildexecd 守护进程参数、stage 目录、secrets、令牌）。

## 四、已知的坑（按踩坑频率排序）

1. **隔离默认值不要改回去**：验收侧默认就是 `acc-` 前缀与 28080/28081，改回生产值会让验收覆盖生产容器。
2. **Caddy admin 端口必须按环境分开**，且 reload 前校验配置文件里的 `admin` 行与 profile 一致（代码已 fail-closed）。
3. **不允许新旧二进制同时存在**：切换前先停旧的验收进程与 timer，确认新二进制就位再跑。
4. **沙箱守护进程是手工 `setsid` 启动的**，退出后 socket 文件会残留，重跑前必须先删，否则客户端连到无人监听的 inode。
5. **沙箱模板需挂 `/bin,/usr/bin,/lib,/lib64,/usr/lib`**，只挂 `/bin` 会因缺动态链接器在沙箱内 `exec` 返回 `code=70`。
6. **沙箱实例上限 8**，长跑会撞 `ERR_SANDBOX_CAPACITY`，需要回收策略（见验收报告待改进项）。
7. **批量 `apt-get install` 前必须 `--dry-run`**：干净镜像上会连带升级 openssh/libpam，可能把 sshd 认证栈弄坏。
8. **不要用 `tar -C /`** 以 root 向根目录解包。
9. **高危操作前保留备用登录通道**：SSH `ControlMaster` 长持久 + 远端常驻 tmux；已通过认证的连接在 sshd 重启后仍然可用。

## 五、待办

1. 沙箱实例回收已加 `ReapStale`（容量满时先回收空闲超 10 分钟的实例再重试一次，仍满才 503）；剩余待办是回收阈值与观测指标
2. 验收侧 Caddy 生命周期自动化（现在是按需启动）
3. 阶段六缺少第二轮重复采样（现有改造前后各一轮），无重复性区间
4. 用例依赖外部网络（GitHub / GHCR），失败归因需人工判断是抖动还是缺陷

细节与证据见 [`docs/acceptance-report.md`](acceptance-report.md)。
