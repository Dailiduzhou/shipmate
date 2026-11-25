-- 本地开发/CI 环境的角色与权限初始化（官方 postgres 镜像 /docker-entrypoint-initdb.d 首次建库执行）。
-- 与生产宿主 scripts/bootstrap.sh 的三权分立姿态逐条对齐：
--   * app_rw        仅业务表 DML；显式剥离 schema 级 CREATE（DATA02 断言的权限基线）；
--   * app_migrator  目标 schema DDL 与 schema_migrations 维护权（PG15+ 默认收回 public.CREATE，
--                    必须显式授予，否则一次性迁移容器无法建元数据表）；
--   * app_backup    备份只读基线（生产另授 pg_read_all_data）。
-- 本文件严禁携带任何秘密：本地与 CI 采用 trust 认证，生产由 bootstrap 生成密码学随机密码。
CREATE ROLE app_rw LOGIN;
CREATE ROLE app_migrator LOGIN;
CREATE ROLE app_backup LOGIN;

-- 迁移账户（仅此账户可执行 DDL）。
GRANT USAGE, CREATE ON SCHEMA public TO app_migrator;
-- 业务账户剥离一切 schema 级 DDL 能力（在线容器自律 + 数据库侧硬拒绝双保险）。
REVOKE CREATE ON SCHEMA public FROM app_rw;
GRANT USAGE ON SCHEMA public TO app_rw, app_backup;
