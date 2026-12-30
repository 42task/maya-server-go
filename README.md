# 码鸭 Go 后端

B0 和 B1 使用同一份 Go API 镜像与共享数据服务。这里只发布后端，管理网页、小程序及原 Node.js 服务继续由 [原仓库](https://github.com/42task/maya-server) 管理。

- [启动与双节点部署](apps/api-go/README.md)
- [HTTP V1 契约](https://github.com/42task/maya-server/blob/5b98b72ccfa107e38f7267644e927812c7e02916/CONTRACT.md)
- [两台服务器共用的 Stack](deploy/compose.go.yml)
- [CI 验证与香港镜像发布](.github/workflows/go-api.yml)

从仓库根目录运行 `bash apps/api-go/smoke.sh` 即可在隔离容器里验证服务。生产环境的健康检查为 `GET /health`，根路径不提供页面。
