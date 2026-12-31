# 码鸭双节点反向代理

**本地验证配置，默认关闭。** 当前网页和客户端继续使用 `https://g.4mr.cn`。网关部署在原站 F 的独立 Stack 中，保留原站 Admin 和 Node.js 以便回滚。B0、B1 只运行后端。

## 入口和分流

| 请求 | 启用代理后的处理方式 |
| --- | --- |
| `g.4mr.cn/api/…`、`/bind` | F 的 Traefik 优先匹配网关，转给 HAProxy，再用 HTTPS 访问一台健康的 Go 节点 |
| `g.4mr.cn/api/health` | 检查代理链路和选中的 Go 节点。响应包括 MySQL、Redis 的联合健康状态和 Go 版本 |
| `g.4mr.cn/health`、`/version.json` | 继续供原仓库的发布验证使用，分别报告 Node 和 Admin 版本 |
| `/`、`/gb`、`/mud/` 及其他路径 | 保留原站路由和独立 Evennia 服务 |
| `g0.4mr.cn`、`g1.4mr.cn`、`go.4mr.cn` | 直连方式不变。此次没有给客户端加切域逻辑 |

参考 XRUGC 前端 [生产配置](https://github.com/gdgeek/vue3.7dgame.com/blob/publish/docker-compose.prod.yml#L11-L12) 和 [按请求分配权重及故障重试](https://github.com/gdgeek/vue3.7dgame.com/blob/publish/docker-entrypoint.sh#L181-L215)。码鸭将代理单独放在 F 上，无需重建网页镜像。XRUGC 用请求 ID 分桶，这里采用加权轮询，并主动探测两个节点。

| F 的变量 | 默认值 | 作用 |
| --- | --- | --- |
| `MAYA_GATEWAY_ACTIVE` | `false` | 不注册对外路由。仅在批准切流、两台都验证通过后启用 |
| `MAYA_G1_MODE` | `balanced` | 两台同时服务。改成 `standby` 时只在 B0 不健康后使用 B1，B0 恢复后自动切回 |
| `MAYA_G0_WEIGHT`、`MAYA_G1_WEIGHT` | 各 `1` | 等权分流。每项可设 1 至 256 的整数，仅在两台共同服务时决定比例 |
| `TRAEFIK_NETWORK`、`TRAEFIK_ENTRYPOINT` | `proxy`、`websecure` | 与原站使用相同的受控网络和 HTTPS 入口 |

每 5 秒以外部 Host 检查一次 `/health`，连续失败两次摘除，连续成功两次恢复。两端初始均需通过检查。只有指定的、无设备签名的查询在连接异常、空响应或 502、503、504 时允许再试一次。账户、令牌、评分和上传写入在发出后不重放。401、403、429 及其他业务响应直接返回。探测收敛前，个别写请求可能失败，应先确认结果。

B1 补机仍由原启动脚本更新 DNS。HAProxy 使用 Docker DNS 并定期刷新上游地址，不固定 IP。上游解析器的缓存仍受 DNS TTL 影响，30 秒刷新不代表 30 秒内一定恢复。B1 的新实例也必须拥有新版 Stack、有效证书和原有云角色。

## 生产启用前的检查

1. 对齐当前 Node.js 和 Go 的接口、数据库迁移及返回值，尤其是卡带库管理员评分、改版标记、排序和分页。原站保留迁移和定时任务，Go 继续使用 `-serve-only`。不要让三台后端各自执行迁移。
2. 先更新两个 Go 服务的镜像及 [B0/B1 共用配置](compose.go.yml)。分别将 `MAYA_GATEWAY_IP` 设为该节点实际看到的 F 固定出口 IP。仅填一个地址，空值拒绝网关请求。将变更同步到 B1 补机配置。原域名的 A 记录不能代替出口核验。
3. F 的 Traefik 必须清理来自公网的转发头并将真实对端追加至 X-Forwarded-For。HAProxy 覆盖专用地址头，B0、B1 的 Traefik 用 ClientIP 限制入口，Go 再核验来源。保留 `TRUST_PROXY=1`。链路不能经过改变源地址的中间代理。
4. 在 F 单独准备 [网关 Stack](compose.gateway.yml)，保持 `MAYA_GATEWAY_ACTIVE=false`。F 继续使用原站证书。连接后端时 SNI 及证书校验分别使用 g0 和 g1，HTTP Host 保留 g。不得关闭证书校验。验证两个 `/health` 直连正常，内部网关 `/api/health` 返回正确的 Go 版本，且两个节点均通过主动探测。
5. 经批准后才把网关路由设为启用。核对管理员扫码、原域 Cookie、设备验签、头像、分页、限流和静态页，确认入口优先级高于原站的 Host 路由。保留原有 Node 和 Admin 配置。

## 故障边界和回滚

- 网关运行时，两台 Go 同时离线会返回 503，网页路径仍由原服务提供。若网关容器自身退出或被 Traefik 移除，原站通用路由可能接回 Node API。若 F 整机或 g 域名不可达，现有客户端不会自动绕过 F。
- 回滚时关闭 `MAYA_GATEWAY_ACTIVE` 并更新网关 Stack。核对原站 `/health` 和 `/version.json` 版本一致，再验证 `/api/v1/games` 与管理员登录。不要回退数据库结构或清空 Redis。

## 复现隔离演练

在仓库根目录执行 `python3 deploy/test_gateway.py`，使用 Docker Compose、Go、Python 3 和 OpenSSL。脚本生成临时证书和内部网络，启动两个本地 Go 进程、独立 MySQL、Redis 和 Traefik。原站页面以独立测试响应模拟，故障状态由测试服务注入。脚本不发布主机端口，也不连接生产库。设置可选的 `MAYA_DRILL_SQL_DIR` 后，会核对原仓库的 039、040 两份 SQL 与 Go 迁移文件是否一致。测试结束后清理本次资源。
