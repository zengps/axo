# AXO · 自托管多渠道 AI 网关

AXO 把多个模型服务接到一个地址上。应用只需要知道 **网关地址、AXO 密钥和模型名**。要换供应商、给某条渠道限制并发，或者排查一次慢请求，直接在 Web 面板里操作，不必逐个修改客户端。

例如，你的编辑器一直请求 `work-chat`。平时它走主渠道；主渠道并发已满时，AXO 会先找能接手这次对话的空闲渠道。如果回答是在重试后才成功的，展开请求就能看到每一次实际使用的渠道、模型、耗时和结果。

[启动网关](#启动网关) · [接入第一条渠道](#接入第一条渠道) · [发送第一条请求](#发送第一条请求) · [配置主备渠道](#配置主备渠道) · [监控与评测](#监控与评测) · [排查问题](#排查问题)

## 可以用它做什么

| 你想解决的问题 | 在 AXO 里怎么做 |
| --- | --- |
| 同一个模型在不同服务商那里名字不同 | 给渠道添加模型映射，让客户端始终使用同一个名称。通过分组查看哪些渠道参与了这个名称的路由。 |
| 高峰时主渠道满载，或者一个站点偶尔出错 | 配置渠道权重、并发上限和重试预算。AXO 根据当前负载和最近的成功、失败记录调整顺序。 |
| 用户只发了一条消息，为什么产生多次上游调用？ | 在「请求」中展开执行记录，区分同渠道重试、换渠道和最终结果；用「追踪」串起同一对话。 |
| 渠道能回答短问题，却做不完整个编程任务 | 先用定时监控看可用性，再用本机 Codex CLI 或 Claude Code 跑专项测试，检查工具调用和实际交付的作品。 |
| 想知道延迟或费用主要来自哪里 | 对照首字耗时、总耗时、用量、模型价格和出口 IP 统计，比较同一渠道在不同网络下的表现。 |

AXO 基于 [AxonHub](https://github.com/looplj/axonhub) 二次开发，提供 Go 后端和内嵌的 Web 面板。**本仓库提供网关源码，不提供模型、账号或额度。** 要完成首次调用，你需要一个自己有权使用的上游 API 地址、密钥和可用模型名。

## 启动网关

先取得源码。以下三种方式任选一种，在仓库根目录执行。只想试用网关可以选 Docker；想从面板直接启动本机评测客户端，请选 Windows 原生方式。

```sh
git clone https://github.com/zengps/axo.git
cd axo
```

### 方式一：Docker 与 SQLite

以下命令使用 Bash 和支持 BuildKit 的 Docker。镜像从本仓库构建，端口只发布到本机，SQLite 数据库及网关的 `data` 目录保存在命名卷 `axo-data` 中。

```bash
docker build -t axo:local .
docker run -d --name axo \
  -p 127.0.0.1:8090:8090 \
  -v axo-data:/app/data \
  -e AXONHUB_SERVER_HOST=0.0.0.0 \
  -e AXONHUB_SERVER_PORT=8090 \
  -e AXONHUB_DB_DIALECT=sqlite3 \
  -e 'AXONHUB_DB_DSN=file:/app/data/axonhub.db?cache=shared&_fk=1&_pragma=journal_mode(WAL)' \
  axo:local
docker logs --tail 30 axo
```

再次启动已停止的容器用 `docker start axo`。要改宿主机端口，只改 `-p` 左侧的 `8090`。容器内的 `127.0.0.1` 指向容器自身；上游模型或代理跑在宿主机时，请填写容器能访问的地址。

<details>
<summary>方式二：Linux / macOS 源码构建</summary>

准备 Go 1.26、Node.js 24、pnpm 10 和 Make。仓库已包含生成的 Go 源码，`llm/` 是本地模块，请保留完整目录结构。

```sh
pnpm --dir frontend install --frozen-lockfile
make build
test -f config.yml || cp config.example.yml config.yml
AXONHUB_SERVER_HOST=127.0.0.1 AXONHUB_SERVER_PORT=8090 ./axonhub
```

`make build` 先构建前端，再把静态资源嵌入可执行文件。正常运行不需要另外启动前端开发服务器。

</details>

<details>
<summary>方式三：Windows 原生构建（PowerShell）</summary>

准备 Go 1.26、Node.js 24 和 pnpm 10。下面的传输辅助程序使用 Windows 的 .NET Framework C# 编译器构建。

```powershell
pnpm --dir frontend install --frozen-lockfile
pnpm --dir frontend run build
New-Item -ItemType Directory -Force internal/server/static/dist | Out-Null
Copy-Item frontend/dist/* internal/server/static/dist -Recurse -Force
go build -tags=nomsgpack -trimpath -o axonhub.exe ./cmd/axonhub
.\tools\codex-xport\build.cmd "$PWD\codex_xport.exe"
if (-not (Test-Path config.yml)) { Copy-Item config.example.yml config.yml }
$env:AXONHUB_SERVER_HOST = '127.0.0.1'
$env:AXONHUB_SERVER_PORT = '8090'
.\axonhub.exe
```

如果需要原生专项测试，先按下方「监控与评测」配置客户端包目录，再在同一个 PowerShell 窗口启动网关。

</details>

打开 [本机面板](http://127.0.0.1:8090/) 创建管理员。访问 [健康检查](http://127.0.0.1:8090/health) 看到 `status` 为 `healthy`，说明网关已启动；这一步还没有请求任何模型。

> [!IMPORTANT]
> 原生方式的示例配置默认监听 `0.0.0.0`，上面的启动命令用环境变量覆盖为本机地址。如果以后直接双击程序或改用系统服务，请先在 `config.yml` 中将 `server.host` 改为 `127.0.0.1`。不要把未初始化的管理面板暴露到公网。

## 接入第一条渠道

先用一条支持文本对话的渠道跑通，再加备用渠道。下面以 OpenAI 兼容的 Chat Completions 接口为例。

1. **添加上游。** 进入「渠道」，新建渠道，按服务商文档选择协议，填写 API Base URL 和上游密钥。这里填 API 地址，不是账号登录页或密钥管理页。
2. **确认真实模型。** 在「支持的模型」中填入服务商实际开放的模型 ID，选择它进行一次渠道测试。测试通过后启用渠道。
3. **设置对外名称。** 在渠道编辑页添加模型映射：左侧填 `work-chat`，右侧选上一步通过测试的真实模型。保存后，在「分组」里确认该渠道参与 `work-chat`。如果已经设置了模型关联或访问限制，也要允许这个名称。
4. **签发客户端密钥。** 在当前项目的「API 密钥」中新建一把有模型调用权限的密钥。下面的请求使用这把 **AXO 密钥**，上游密钥只留在渠道配置中。

## 发送第一条请求

保留网关运行，在另一个终端选一段命令运行。提示输入密钥时，粘贴刚创建的 AXO 密钥。示例会发起一次真实生成，可能消耗上游额度。

**Bash（curl 7.76 或更新版本）**

```bash
read -rsp 'AXO API Key: ' AXO_API_KEY; printf '\n'
curl -sS --fail-with-body http://127.0.0.1:8090/v1/chat/completions \
  -H "Authorization: Bearer $AXO_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"work-chat","messages":[{"role":"user","content":"请用两句话解释，为什么一个请求可能对应多次上游执行？"}],"stream":false}'
unset AXO_API_KEY
```

<details>
<summary>Windows PowerShell 7 示例</summary>

```powershell
$key = Read-Host 'AXO API Key' -AsSecureString
$body = @{
    model = 'work-chat'
    messages = @(@{ role = 'user'; content = '请用两句话解释，为什么一个请求可能对应多次上游执行？' })
    stream = $false
} | ConvertTo-Json -Depth 4
$params = @{
    Uri = 'http://127.0.0.1:8090/v1/chat/completions'
    Method = 'Post'
    Authentication = 'Bearer'
    Token = $key
    AllowUnencryptedAuthentication = $true  # 仅限本机回环地址；远程使用 HTTPS 并删除此行
    ContentType = 'application/json; charset=utf-8'
    Body = $body
}
(Invoke-RestMethod @params).choices[0].message.content
Remove-Variable key, params
```

</details>

成功时，回答在 `choices[0].message.content`。打开「请求」找到这条 `work-chat` 记录，展开后核对实际模型与渠道。**能列出模型、渠道测试成功、客户端成功收到回答，是三件不同的事。**

### 接入已有工具

| 客户端或协议 | 填写的地址或请求路径 | 参考 |
| --- | --- | --- |
| OpenAI 兼容 SDK | Base URL：`http://127.0.0.1:8090/v1` | [Chat Completions](docs/zh/api-reference/openai-api.md) |
| Codex CLI | Base URL 同上，选择 `responses`，请求发往 `/v1/responses` | [Codex 配置](docs/zh/guides/codex-integration.md) |
| Claude Code | `ANTHROPIC_BASE_URL=http://127.0.0.1:8090/anthropic` | [Claude Code 配置](docs/zh/guides/claude-code-integration.md) |
| Gemini 原生 API | `POST /gemini/v1beta/models/{model}:generateContent` | [Gemini 接口](docs/zh/api-reference/gemini-api.md) |

SDK 通常会自动追加具体端点，不要把 `/chat/completions` 再写进 Base URL。工具、图片和长对话能否跨协议工作，取决于目标模型和上游实际支持的能力。

## 配置主备渠道

假设两家服务都能处理日常编程任务，第一家价格较低，但只允许两个并发请求。可以这样起步：

| 渠道 | 对外名称 | 映射目标 | 示例权重 | 并发上限 |
| --- | --- | --- | ---: | ---: |
| 主渠道 A | `work-chat` | A 提供的真实模型 ID | 90 | 2 |
| 备用渠道 B | `work-chat` | B 提供的真实模型 ID | 60 | 4 |

将两条渠道放在同一优先级，并在系统设置中开启故障转移。权重表示偏好，**不是固定流量百分比**。只要客户端仍然请求 `work-chat`，以后替换 A 的模型只需改 A 的映射。

- **A 正在处理两个请求**：第三个请求如果能由 B 接手，就直接使用 B，不消耗一次失败重试。所有合格渠道都满载时才排队。绑定上游会话或特定工具的请求可能不能迁移。
- **A 在输出前报错**：按同渠道重试和换渠道预算处理。连续失败会让 A 暂时后移，后续成功或经过一段时间后逐步恢复，不会修改手填权重或关闭渠道。
- **A 已经输出部分回答再断流**：网关不会自动重放整轮请求，以免重复交付文本或执行工具。

一个客户端请求可以对应多次上游执行。排查时，先看「请求」里的最终结果，再逐次看失败原因；分组页显示的是当前候选顺序，不能用来倒推历史请求。

## 监控与评测

| 入口 | 适合回答的问题 | 查看结果 |
| --- | --- | --- |
| 渠道测试 | 这个模型现在能回复吗？ | 单次结果和错误详情 |
| 监控 | 过去一段时间是否稳定？ | 定时探测、题目轮换、成功率和延迟 |
| 专项测试 | 指定渠道能否完成多轮工具任务？ | 本机原生终端、请求数、回复数、工具调用数及终态 |
| AXO 评测台 | 不同渠道交付的结果有什么差别？ | 按渠道和模型浏览作品、预览 HTML、评分和查看历史 |
| 保活 | 如何按计划轮换任务观察长期表现？ | 分组计划、任务分类、耗时和运行记录 |

定时计划独立于普通请求的渠道开关。**要停止自动调用，请在相应页面关闭计划。** 测试和保活都会发出真实请求；一条任务消息也可能触发多轮模型计费。

### 在 Windows 上运行一次原生专项测试

普通 API 调用不需要安装 CLI。只有希望从面板拉起客户端时，才需要在已登录的 Windows 桌面上原生运行 AXO。Linux 容器不能直接打开宿主机的桌面客户端。

1. 安装 Codex CLI 或 Claude Code，确认能在本机独立启动。若通过 npm 全局安装，可以按需设置以下变量。变量指向**包目录**，不是命令快捷方式或可执行文件。

   ```powershell
   $packages = npm root -g
   $env:AXO_CODEX_PACKAGE_DIR = Join-Path $packages '@openai\codex'
   $env:AXO_CLAUDE_PACKAGE_DIR = Join-Path $packages '@anthropic-ai\claude-code'
   ```

2. 在桌面创建 UTF-8 编码的 `测试题.txt`。要轮换题目，可在桌面的 `AXO 专项题库` 文件夹放入多个 `.txt` 文件。可以从下面的任务开始：

   > 制作一个可离线打开的单页旅行预算计算器。支持添加交通、住宿和餐饮支出，实时计算总额和人均费用。将完整 HTML 保存在当前工作目录，验证人数为零时的提示，再说明验证结果。

3. 在设置变量的终端启动 AXO，从本机面板进入「专项测试」，选定渠道、模型和对应客户端。完成后在「AXO 评测台」查看作品。专项测试固定目标，不会用其他渠道的成功替代被测渠道的结果。

已保存的完整网页与任务是否成功分开记录。例如，客户端写完网页后在自检阶段断流，评测台可能仍能预览作品，但任务会保留失败状态。只运行可信题目，并注意本机客户端的文件和工具权限。

## 排查问题

| 现象 | 优先检查 |
| --- | --- |
| `/health` 正常，但调用提示未授权 | 客户端是否使用 AXO 签发的密钥？密钥是否属于当前项目、具备调用权限？ |
| 渠道测试成功，客户端找不到模型 | 核对请求模型名、映射方向、渠道启用状态、分组参与状态和密钥的模型限制。 |
| 看到其他渠道空闲，当前请求仍在排队 | 查看空闲渠道是否属于这次请求的候选，能否接手当前协议、工具和历史。 |
| 请求页找不到刚才的监控或专项任务 | 列表默认只显示外部调用。将来源切到「全部」或「测试」。 |
| 短问题成功，长任务失败 | 展开最后几次执行，区分等待首个流式事件超时、输出后断流、客户端取消和没有交付文件。 |
| 容器重建后像是全新实例 | 检查是否仍挂载原来的卷，以及 SQLite 连接串是否指向卷内的同一数据库。 |

## 配置与维护

- **配置**：以 [config.example.yml](config.example.yml) 为模板。环境变量优先于配置文件。需要 PostgreSQL 时可参考 [Compose 示例](docker-compose.yml)，先准备 `config.yml`，设置 `AXONHUB_IMAGE`、`POSTGRES_IMAGE` 与 `DB_PASSWORD`。要运行本仓库的版本，应使用自己构建的 AXO 镜像。
- **数据**：升级前备份配置、数据库和程序旁的 `data/` 目录。使用 SQLite 时，先停服再复制数据库及其 WAL 文件，或使用 SQLite 的在线备份工具。不要将账号、密钥、请求正文、作品或数据卷提交到 GitHub。
- **费用**：模型价格可手填，也可从参考价格匹配。更换价格卡的模型时会保留已有报价与分时规则；请核对计价单位。面板费用是按配置计算的估算值，以服务商账单为准。
- **远程访问**：管理面板优先保留在私有网络。对外提供 API 时使用 HTTPS、最小权限的项目密钥和访问控制。报告问题前，请去掉请求头中的凭据、私人地址和对话内容。

更多中文资料：[渠道配置](docs/zh/guides/channel-management.md) · [模型关联](docs/zh/guides/model-management.md) · [密钥配置文件](docs/zh/guides/api-key-profiles.md) · [使用权限](docs/zh/guides/permissions.md) · [追踪](docs/zh/guides/tracing.md) · [更新记录](CHANGELOG.md)

## 来源与许可

上游版本为 [AxonHub](https://github.com/looplj/axonhub) `v1.0.0-beta10`。部分模块改编自 [Octopus](https://github.com/bestruirui/octopus)。组合项目不能仅按 Apache-2.0 分发；分发或通过网络提供修改后的程序时，请遵守相应的源码提供义务。详见[第三方声明](NOTICE-axo.md)、[上游许可](LICENSE)、[LLM 许可](llm/LICENSE)和 [AGPL-3.0](licenses/Octopus-AGPL-3.0.txt)。
