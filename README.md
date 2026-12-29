# AXO · 多渠道模型网关

AXO 基于 [AxonHub](https://github.com/looplj/axonhub) 二次开发。在一个面板内管理模型映射、渠道权重、故障转移、出口和价格，跟踪一次请求在各渠道上的实际执行情况。

**本次更新**：评测台把请求、回复和工具调用排成三列。原生测试在写完网页后的自检阶段失败，退出客户端仍可预览完整的 HTML，不会误记成功。渠道价格卡换模型时保留原价和分时规则，空卡仍可自动查价。详见[更新记录](CHANGELOG.md)。

## 从哪里开始

| 用途 | 入口 |
| --- | --- |
| 组织渠道和模型 | 在渠道中配置上游及可用模型，通过分组映射对外提供统一模型名。 |
| 排查一次失败 | 请求页默认显示外部调用。切到全部请求，可查看监控和专项任务；展开执行记录，核对实际模型和重试。 |
| 比较渠道表现 | 监控适合短请求；专项测试在 Windows 上启动本机客户端，评测台保存作品；独立保活按任务库轮转。 |
| 管理价格 | 可先复制一张已有价格卡，再改副本的模型，保留原模型报价。需要重新取价时，再主动匹配。 |

## 从源码构建

需要 Go 1.26、Node.js 24、pnpm 10。仓库根目录已包含生成的 Go 源码，`llm` 是本地模块。使用支持 Make 的环境：

```sh
pnpm --dir frontend install --frozen-lockfile
make build
```

Windows PowerShell 可按下面顺序构建。先把前端文件复制到嵌入目录，再编译网关：

```powershell
pnpm --dir frontend install --frozen-lockfile
pnpm --dir frontend run build
New-Item -ItemType Directory -Force internal/server/static/dist | Out-Null
Copy-Item frontend/dist/* internal/server/static/dist -Recurse -Force
go build -tags=nomsgpack -trimpath -o axonhub.exe ./cmd/axonhub
.\tools\codex-xport\build.cmd "$PWD\codex_xport.exe"
```

也可以在仓库根目录运行 `docker build -t axo:local .` 构建 Linux 镜像。镜像不包含 Windows 桌面客户端。

## 首次运行

1. 将 [config.example.yml](config.example.yml) 复制为 `config.yml`，按本机环境设置数据库和监听地址。仅供本机使用时，将 `server.host` 设为 `127.0.0.1`。
2. 在配置文件所在目录启动 `./axonhub` 或 `./axonhub.exe`。按配置的端口打开面板，初始化管理员，再添加自己的渠道。默认健康检查路径为 `/health`。
3. 使用 Windows 本机专项任务时，通过 `AXO_CODEX_PACKAGE_DIR` 和 `AXO_CLAUDE_PACKAGE_DIR` 指定已安装的 `@openai/codex`、`@anthropic-ai/claude-code` 包目录的绝对路径。两者可独立配置。需要 Antigravity OAuth 时，在启动前配置自己的 `AXO_ANTIGRAVITY_CLIENT_ID` 和 `AXO_ANTIGRAVITY_CLIENT_SECRET`。

这是**源码快照，不是业务备份**。账号、密钥、数据库、请求日志、作品、代理订阅和私人部署脚本不随仓库迁移。不要提交 `config.yml` 或本机环境文件。管理入口请保持私有，勿直接暴露到公网。

## 来源与许可

上游版本为 AxonHub `v1.0.0-beta10`。部分模块改编自 Octopus；组合项目不能仅按 Apache-2.0 分发。请阅读[第三方声明](NOTICE-axo.md)、[上游许可](LICENSE)、[LLM 许可](llm/LICENSE)和 [AGPL-3.0](licenses/Octopus-AGPL-3.0.txt)。
