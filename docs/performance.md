# k6 性能基线

用于比较同一运行环境下的代码改动，不是生产容量或 SLA。默认只压测本机临时 API，不接受外部目标地址、数据库地址或已有账号。

## 如何复测

在 Linux 或 macOS 上以非 root 用户运行。需要 Go（版本见 [go.mod](../backend/go.mod)）、k6、PostgreSQL 16 的 `initdb`、`pg_ctl`、`psql`、Redis 7 的 `redis-server`、带 PostgreSQL 驱动的 `migrate`、Python 3、Bash、Git、OpenSSL、curl、ps、awk 和 jq。工具需在 PATH 中；不需要 Docker，也不用先启动项目。CI 使用的版本与安装方式见 [acceptance.yml](../.github/workflows/acceptance.yml)。

```bash
# 完整基线：4 个并发虚拟用户，每组 15 秒，后台列表额外准备 1 万条记录
make perf-baseline

# 与自动 CI 相同的短测，只判断功能及采样是否正常
PERF_VUS=2 PERF_SECONDS=3 make perf-baseline

# 同机比较更大的用户表，注意本机内存、磁盘及 CPU 余量
PERF_ROWS=100000 make perf-baseline
```

`PERF_VUS` 允许 1–32，`PERF_SECONDS` 允许 1–300，`PERF_ROWS` 允许 20–100000。每次运行创建独立目录，结束后清理 API、数据库和 Redis 进程及临时数据。聚合报告保留在 `tmp/perf/run.*/`（Git 忽略）。`environment.json` 记录提交、版本、负载参数与 Redis 恢复耗时；每个场景另存一个 JSON，不记录令牌、凭据和响应正文。只比较相同条件下的多次结果，建议至少跑三次取中位数。

[验收工作流](../.github/workflows/acceptance.yml) 在部署清单、配置、迁移、测试脚本等关联文件变更时触发短测；手动运行执行完整基线。结果以 `k6-baseline-*` 附件保留 14 天。业务断言失败、没有样本或采集缺失会使任务失败；不按机器相关的 RPS 或延迟设硬门槛。

## 测量口径

- [启动脚本](../scripts/perf-baseline.sh) 编译 API 和 Seed，在临时 PostgreSQL 中回放迁移。数据库与 Redis 只监听私有 Unix 套接字，API 只监听 `127.0.0.1` 的临时端口。应用使用 `APP_ENV=test`、bcrypt cost 12、严格 Redis 限流存储和鉴权失败关闭；仅对该进程把三组限流额度调至每分钟 100 万，避免测到默认 429。
- [k6 场景](../tests/performance/baseline.js) 逐组运行固定数量的 VU，无额外思考时间。每个 VU 独立登录，刷新时只使用刚换发的令牌；管理端 VU 共用测试管理员、各自持有会话。列表按 `fixture-` 搜索第 1 页、每页 20 条，核对总数。Todo 每轮串行创建、读取、更新、删除自己的记录。
- 各接口延迟取 k6 的请求耗时，不计初始建连和非登录场景的准备登录。RPS 为接口样本数除以该组实际运行时间（含准备登录和在途请求收尾）。同一 Todo 循环四个端点的 RPS 不能各自理解为单端点极限吞吐。
- `api_delta` 记录场景前后 API 进程 CPU 秒数和 SQL、Redis 连接池计数增量。CPU 时间可跨核累加，`ps` 精度依平台而异；Redis 连接池命中不等于业务缓存命中。
- 最后只停止测试自己的 Redis。`/health` 必须仍然返回 200，`/ready` 必须返回 503、业务码 50002，且只有 Redis 探测失败。重启空 Redis 后等待就绪，再登录并读取资料 2 秒。恢复耗时包含进程启动、连接重建和探测间隔，不代表旧会话恢复。

## 首次实测

API 提交 `215239e`，Apple M5（10 核、16 GiB），Darwin arm64，Go 1.26.12、PostgreSQL 16.16、Redis 7.4.12、k6 2.4.0。单次默认参数运行，压测端、API 和存储都在同机，未经过 Ingress 或 TLS。下表延迟为毫秒。

| 场景 | 样本数 | RPS | P95 | P99 |
|---|---:|---:|---:|---:|
| 密码登录 | 320 | 21.2 | 192.19 | 202.82 |
| 刷新令牌 | 158902 | 10592.5 | 1.37 | 1.82 |
| 用户资料 | 172775 | 11518.0 | 1.48 | 1.92 |
| Todo 创建 | 25710 | 1713.7 | 2.12 | 2.53 |
| Todo 读取 | 25710 | 1713.7 | 1.68 | 2.03 |
| Todo 更新 | 25710 | 1713.7 | 1.92 | 2.33 |
| Todo 删除 | 25710 | 1713.7 | 1.68 | 2.07 |
| 管理端用户搜索 | 31500 | 2099.8 | 3.42 | 3.98 |
| Redis 停止：存活探针 | 736 | 48.8 | 0.37 | 0.51 |
| Redis 停止：就绪探针（预期 503） | 736 | 48.8 | 117.52 | 126.51 |
| Redis 恢复：用户资料 | 21959 | 10973.0 | 1.40 | 1.78 |

本次共 489788 次业务检查（含准备登录），全部符合预期。登录组 API 消耗约 60.01 CPU 秒；全程 SQL 连接池等待次数、Redis 连接池等待超时次数均为 0。Redis 重启到 `/ready` 恢复实测 973 毫秒。
