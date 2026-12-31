# 码鸭 Go API

本仓库将 `g.4mr.cn` 的 Node.js 24 / Express 5 服务移植到 Go，基线提交为 `ce24fccde8aba2b242b6ea5cc3783768d4ffbda8`。小程序、眼镜、Admin 和网页继续使用同一套 V1 接口。本仓库只包含 Go 后端、SQL、图库数据及测试。Node.js 对照版本仅在测试中检出。Go 进程独立提供服务，运行时不需要 Node.js。独立的 Evennia 服务仍负责 `/mud/`。

生产版在构建时从香港仓库中固定摘要的后端镜像提取封面索引，校验 SHA-256 后随 Go 镜像一同发布。扩展图库不进入公开仓库。基础版本提供 100 张插画，有扩展索引时共 2309 张。已获得该镜像读取权限的开发者可先在仓库根目录运行 `bash scripts/ci/cover-catalog.sh`。共享库最多 4096 张，设备请求 `page=1` 至 `32`，每页 128 张。个人库最多 128 张。

## 手柄找游戏

`GET /api/v1/games/pocket-gb/gb/controller` 使用已验证手机号的微信小程序会话及当前游戏的签名绑定。请求无查询参数，响应禁止缓存。每个 IP 每分钟最多 120 次，每个账号每分钟最多 30 次。

响应含 `bindingId` 和完整的 `games` 数组。个人库最多 128 款，启用专用包的有效 Root 共享库最多 4096 款。各库按更新时间降序、SHA 升序排列，相同 SHA 优先个人库。每项只含 `name`、`sha`、`system` 和 `personal`。手机合并内置游戏后在本地搜索及分批显示。

## 卡带评分

- `POST /api/v1/admin/gb/rating` 要求同源管理员会话，仅接受 `sha` 和 `rating`。共享库评分范围为 1 到 10 分，最多一位小数。传 `null` 清除管理员评分。每名管理员每分钟最多请求 60 次。
- `GET /api/v1/admin/gb/library` 和 `GET /api/v1/admin/gb/personal/library` 默认按评分降序排列。共享库优先采用本库管理员评分，同时保留 Nintendo Life 玩家评分和票数。个人库不使用共享库的管理员评分。已识别的改版卡带标记为 `romHack`，排在未评分原版之后，不可另行评分。
- `GET /api/v1/gb/games` 和 `GET /api/v1/games/:gameId/gb/games` 仅在传入单个 `sort=nintendoLife` 时按评分排序，先筛选兼容卡带并排序，再分页。旧客户端保持原有顺序和字段。默认黑白封面使用与 Node 相同的 4096 字节数据，避免解码取整差异。
- 迁移 039 根据 `gb-nintendo-life.json` 按卡带指纹导入玩家评分，重复执行时保留相同或更新的版本。040 给共享库新增可空的 `admin_rating`。在共用数据库上先确认这两项已由迁移服务完成，两台 Go 服务均继续使用 `-serve-only`。

## 本机快速验证

从仓库根目录运行，需 Docker Compose v2、Bash、OpenSSL 和 curl。

```sh
bash apps/api-go/smoke.sh
```

脚本使用随机的 Compose 项目名、独立测试数据、回环端口和测试配置，不读取项目 `.env`。它构建 Linux amd64 镜像，启动 MySQL 8.4、Redis 8.4 和 Go API，检查健康、游戏列表、绑定页、榜单、未授权访问和 API 重启。结束时清理本次容器与数据卷。首次构建需要下载依赖和镜像。

## 保持本地服务运行

在仓库根目录执行 `cp -n .env.example .env`，填好独立的微信配置和两个不同的数据库密码。只在需要初始化管理员时设置 `ROOT_PHONE`。本地没有腾讯云 CVM 角色时，将下表中的三个 COS 配置都留空。

```sh
docker compose -p maya-go up -d --build --wait
curl -fsS http://127.0.0.1:3000/health
docker compose -p maya-go logs --tail=50 api
```

服务无网页，查看 `http://127.0.0.1:3000/api/v1/games`。更换端口时一并修改 `API_PORT` 和 `PUBLIC_ORIGIN`。用 `docker compose -p maya-go down` 停止并保留 MySQL 数据卷。该项目名适用于新建本地环境，升级已有部署时沿用原项目名与数据卷。

## 直接运行二进制包

Linux x86-64 选 `maya-api-linux-amd64.tar.gz`，Apple 芯片 Mac 选 `maya-api-darwin-arm64.tar.gz`。解压后进入包含 `maya-api` 与 `database/` 的目录。包内只有 API、SQL、图库和说明，另需可连接的 MySQL 和 Redis。由进程管理器或 shell 注入下表的环境变量。直接启动不会自动加载 `.env`。

```sh
DATABASE_DIR=./database HOST=127.0.0.1 PORT=8080 ./maya-api -migrate-and-serve
```

另开终端运行 `curl -fsS http://127.0.0.1:8080/health` 或 `PORT=8080 ./maya-api -healthcheck`。只运行迁移用 `-migrate`，已迁移的库可省略启动参数。服务收到 SIGTERM 或 Ctrl+C 时停止接收请求并等待当前请求结束。

| 环境变量 | 使用说明 |
| --- | --- |
| `WECHAT_APP_ID`、`WECHAT_APP_SECRET`、`PUBLIC_ORIGIN` | 必填。使用客户端配置的 HTTPS 源，末尾不带斜线。本地可用 HTTP 回环地址。 |
| `MYSQL_HOST`、`MYSQL_PORT`、`MYSQL_DATABASE`、`MYSQL_USER`、`MYSQL_PASSWORD` | 使用已有数据库与应用账号。默认主机 127.0.0.1、端口 3306、库名与用户名 leqi。Compose 另需 `MYSQL_ROOT_PASSWORD` 初始化数据库。 |
| `REDIS_URL` | 默认连接本机 Redis 的 6379 端口。升级时保留原 Redis 实例和库号。 |
| `DEVICE_SIGNING_SECRET`、`DEVICE_SIGNING_REQUIRED` | 保留原签名密钥及开关。若原来从微信密钥派生，继续使用相同派生配置。 |
| `ROOT_PHONE`、`ADMIN_LOGIN_ENV_VERSION` | 首个管理员初始化、扫码登录的小程序版本。默认使用 release。 |
| `ROKID_DEVELOPER_SK` | 沿用 Rokid 身份核验的开发者配置。 |
| `AVATAR_COS_BUCKET`、`AVATAR_COS_REGION`、`AVATAR_COS_ROLE_NAME` | 头像和卡带存储依赖原 COS 桶和 CVM 角色。三项须同时设置或同时留空。 |
| `HOST`、`PORT`、`TRUST_PROXY` | 默认监听所有接口的 8080 端口。直连为 0，B0/B1 的 Traefik 后为 1，原站两层代理为 2。 |
| `MAYA_GATEWAY_IP` | 可选。仅允许来自此固定出口的 g 网关提交原客户端 IP。详见[网关配置](../../deploy/GATEWAY.md)。 |
| `DATABASE_DIR`、`GIT_COMMIT` | 从源码目录运行时默认读取 `../api/database`。镜像自动配置资源目录和版本。独立包默认版本为 development，可注入完整的 40 位小写提交号。 |

## 源码构建和测试

使用 go.mod 指定的 Go 版本。在仓库根目录运行 `bash apps/api-go/package.sh` 可生成上述两个包和 `artifacts/maya-api.sha256`。只构建当前系统时可执行以下命令。

```sh
mkdir -p artifacts
cd apps/api-go
go mod verify
go vet ./...
go test -tags nodynamic ./...
CGO_ENABLED=0 go build -tags nodynamic -trimpath -o ../../artifacts/maya-api .
```

公开 CI 使用 126 条 V1 路由清单、真实 MySQL 和 Redis 进行测试。仅本地跨版本互通需要原私有仓库的读取权限，另需 Node.js 24、pnpm 和支持竞态检测的 Go 环境。重新回到仓库根目录，使用专用临时数据库。没有指定测试环境时，依赖数据库和原服务的测试会跳过。

```sh
git clone --no-checkout https://github.com/42task/maya-server.git .baseline
git -C .baseline checkout ce24fccde8aba2b242b6ea5cc3783768d4ffbda8 -- apps/api
cp -R .baseline/apps/api/{src,package.json,pnpm-lock.yaml,tsconfig.json} apps/api/
pnpm --dir apps/api install --frozen-lockfile --ignore-scripts
docker compose -p maya-go-tests -f compose.test.yml up -d --wait
(
  cd apps/api-go
  TEST_MYSQL_PORT=13316 TEST_REDIS_URL=redis://127.0.0.1:16386 \
    TEST_NODE_INTEROP=1 go test -tags nodynamic -race -count=1 -v ./...
)
docker compose -p maya-go-tests -f compose.test.yml down -v
```

`TestNodeInterop` 枚举原 Express 的方法和路径，逐条比对 Go 的路由注册。随后通过跨版本 HTTP 流程核对配对、设备签名、登录状态、成绩、榜单、管理权限等行为。路由注册检查不代表每条路径的所有业务分支都经真实客户端验证。第三方服务使用测试替身，线上服务不开放模拟登录。

## 双节点部署

本仓库的 `main` 与 `develop` 分支执行验证，`publish` 发布后端。原仓库继续单独管理 Node.js 和 Admin。CI 推送独立的 `maya-api-go:sha-<提交号>`、`maya-api-go:publish` 和 `maya-api-go:latest`，两个节点分别由现有 Watchtower 拉取。启用仓库变量 `MAYA_GO_VERIFY_NODES=true` 后，还会等待两个节点的健康检查返回同一发布提交号。

- 在 B0 和 B1 使用相同的 [Stack](../../deploy/compose.go.yml)，只连接现有外部网络 proxy，不暴露宿主机端口。网关采用现有 letsencrypt HTTP 验证。B0 设置 `MAYA_TLS_HOST=g0.4mr.cn` 和 `MAYA_TLS_ALIAS=go.4mr.cn`，B1 设置 `MAYA_TLS_HOST=g1.4mr.cn`，别名留空。只为 DNS 指向本机的域名请求证书。变更解析时须同步目标机证书范围。两个节点都接受 g0、g1、go。DNS 使用指向已有后端主机名的 CNAME，避免把竞价实例的公网 IP 固定到新域名中。一个域名解析到一台机器时，自动补机与跨节点摘除故障流量是两件事。
- 两端使用统一的 `PUBLIC_ORIGIN` 和 `ADDITIONAL_PUBLIC_ORIGINS` 允许列表。Traefik 保留原 Host，绑定二维码、浏览器来源校验和设备签名使用本次请求的实际源。旧小程序扫码仍从原站进行。
- 从受控配置注入与原服务一致的微信、Rokid、设备签名和业务库连接。三台 API 共享腾讯云的同一个 MySQL 库和同一 Redis 逻辑库。不要在代码、镜像或日志中放入口令。旧 Redis 的临时票据不会自动复制，切换时预留票据和签名窗口，保持设备密钥不变。云 Redis 需支持 GETDEL、SET NX EX 与 Lua。不要清空共享实例。
- Go 仓库的迁移基线为 040。Go Stack 启动只提供服务，不重跑数据迁移或定时清理。未来的兼容性迁移在备份确认后单独执行一次。在 B1 补机使用的镜像或初始化流程中同步此 Stack，确认实际绑定的云角色支持头像与卡带。仅在当前 B1 上点部署不能保证下次补机自动恢复。
- 从仓库根目录执行 `node scripts/ci/go-api.mjs health "$(git rev-parse HEAD)"`，再分别核对两台主机上的两个 Host、TLS 和原站版本。恢复时可将 Go 服务固定到上一版不可变标签。原站继续提供 Node.js 接口和 Admin。回退 API 不会撤销数据库迁移。
