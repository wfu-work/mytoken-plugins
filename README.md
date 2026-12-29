# 词渡 · myToken 插件市场

本仓库维护 30 个官方插件的源码、Go SDK、市场清单、投稿审核和跨平台打包发布工具。克隆本仓库即可独立构建和测试插件。使用词渡客户端可以在「插件中心」浏览、审阅权限和安装，无需手动运行下载的程序。

- [最新市场发行版](https://github.com/wfu-work/mytoken-plugins/releases/latest)
- [稳定市场索引](https://github.com/wfu-work/mytoken-plugins/releases/latest/download/index.json) 和 [索引签名](https://github.com/wfu-work/mytoken-plugins/releases/latest/download/index.json.sig)
- [官方公钥](market.pub) · [官方插件](plugins) · [开发者投稿](CONTRIBUTING.md)

## 开发与构建

使用 Go 1.27.3、GNU Make、Bash 和 tar。所有 Go 目标均设置 `CGO_ENABLED=0`。

| 目录 | 内容 |
| --- | --- |
| [plugins](plugins) | 每个官方插件一个目录，包含 Go 模块、源码、测试、运行清单与市场信息 |
| [sdk/plugin-go](sdk/plugin-go) | MIT 许可的 sidecar、sdui、plugintest 和[版本化能力说明](sdk/plugin-go/CAPABILITIES.md) |
| [sdk/schema](sdk/schema) | 插件清单和 SDUI 的 JSON Schema |
| [community](community) | 已审核的第三方插件，每个 ID 只包含 listing.json |
| [submissions](submissions) | 社区投稿，审核通过前不会进入发行包 |
| [scripts/release](scripts/release) 和 [tools/pluginmanifest](tools/pluginmanifest) | 归档、跨平台入口转换与发布脚本 |

```sh
make gate                 # 校验清单和签名快照，测试工具、SDK 和全部插件
make plugins              # 当前系统和架构，输出到 build/plugins
make plugins PLUGIN_TARGETS=linux/amd64,windows/arm64
make starter-plugins      # 本地开发包，输出到 build/starter
make market-plan          # 预览构建、复用和移除项，无需私钥
make market-build         # 只打包变更插件的六个平台，默认输出到 build/market
make market-build FULL=1  # 强制全量打包
```

每个插件都是独立的 Go 模块，使用 `../../sdk/plugin-go`。根目录的 `go test ./...` 只遍历工具模块，完整检查请执行 `make gate`。开发单个插件可以运行下列命令。

```sh
(cd plugins/provider-codex-cli && CGO_ENABLED=0 go test ./...)
```

### 维护官方插件

以 [Codex CLI](plugins/provider-codex-cli) 为例，在同一目录维护两份用途不同的文件。

- [manifest.json](plugins/provider-codex-cli/manifest.json) 定义插件 ID、版本、入口、权限和运行能力。打包和生成市场索引均读取这份文件。
- [market.json](plugins/provider-codex-cli/market.json) 只包含分类 `category`、可选推荐标记 `featured` 和版本历史 `history`。在首行记录新版本、变更和权限变化，版本与运行清单保持一致。

`make review` 校验官方模块和社区清单。工具按清单中的 ID 识别插件，目录名可以不同。生成索引时先列出推荐项，同组按 ID 排序。市场信息只进入索引，安装包仍只包含运行清单和入口文件。已签名的 `index.json` 与 `index.json.sig` 由发布流程更新，日常开发请保留原始字节。

本地开发包可以通过客户端的插件中心导入。正式安装程序只使用固定索引中可验签的归档。请勿向仓库提交构建产物、账号凭据或私钥。

### 增量发布

发布工具先用 `market.pub` 验证仓库根目录的上一版索引。对每个插件比较运行清单和源码摘要，再比较 SDK、打包脚本、清单工具与 Go 版本声明的共同摘要。首次从没有摘要的旧索引升级时，工具读取签名索引所指向的 Git 标签，检查其提交历史和索引字节。浅克隆需先补齐历史和标签，或使用 `FULL=1`。

| 变更 | 发布结果 |
| --- | --- |
| 新插件或插件升级 | 每个官方插件构建 6 个包。运行代码、依赖、清单或社区提交变更时必须提升版本号并更新历史 |
| 仅修改市场分类、推荐、发布说明、测试或文档 | 复用已有包。仅更新市场信息时只上传新索引和签名 |
| 移除插件 | 新索引不再列出该插件 |
| SDK 运行代码、打包工具或工具链版本变化 | 重建所有官方插件。需要通知已安装用户升级时，仍应提升相应插件的版本号 |

例如，30 个插件中只有一个升级时，发布任务构建并上传 6 个包，复用其余 174 个。每个复用记录保留原始签名、大小和摘要，`release` 指向最初上传它的标签。发布前按标签核对 GitHub 资产摘要，缺包或摘要不符会中止发布。请保留仍被索引或客户端引用的历史 Release，不要覆盖旧包。

首次增量发布前请先升级网关。完整发行使用 schema 1，含历史引用时使用 schema 2。只支持 schema 1 的客户端无法刷新增量索引。兼容期可用 `make market-release FULL=1` 或在手动工作流勾选 `full`。分开执行构建和签名时请给两步传入相同的 `FULL` 值。

## 使用私有仓库或镜像

工具使用 Go 1.27.3，构建环境设置 `CGO_ENABLED=0`。在独立工作区内准备审核过的完整清单 `registry/<id>/listing.json` 和目标平台的归档，归档命名为 `<id>-<version>-<os>-<arch>.mtpkg`。每个 tar.gz 只含 manifest.json 与清单指定的入口文件。Windows Sidecar 的入口带 .exe。

```sh
export CGO_ENABLED=0
go run . keygen -key "$HOME/my-market.key" -pub private.pub
go run . review -registry registry
go run . build -registry registry -key "$HOME/my-market.key" -pub private.pub -dir dist -targets linux/amd64,windows/amd64
go run . verify -dir dist -pub private.pub
```

把 dist 中的 index.json、index.json.sig 和对应归档放到同一 HTTPS 路径，在词渡插件源中添加私有源，填写 index.json 地址和 private.pub 中的公钥，可选 Bearer 凭证。内网地址需要网关允许私有地址。保管好签名种子，绝不能提交到 Git 或分发给客户端。

镜像需将当前官方索引、签名和索引引用的全部归档放在同一目录。先运行 `go run . verify -dir . -index-only`，再用 `go run . files -dir . -origins` 列出历史标签、摘要和文件名，`go run . files -dir . -new-only` 列出当前 Release 的新包。补齐归档后用 `go run . verify -dir <镜像目录>` 离线验签。

## 维护与验证

构建阶段执行 `go run . check-packages -incremental -dir build/market`，校验新包的目标平台、可执行文件格式、架构和清单。这个命令无需私钥，也不会写入索引。索引采用 UTF-8 JSON。index.json.sig 是对原始文件字节的 Ed25519 签名，十六进制编码。索引内每个目标同时声明文件名、字节数、SHA-256 和完整归档的 Ed25519 签名。不要重新格式化已签名的 JSON。

```sh
export CGO_ENABLED=0
make gate
```

首次信任从客户端内置公钥或独立渠道取得。新索引不再写入 `expires_at`，无需按期重新发布。新版网关和发布工具验证旧索引的原始签名，忽略旧的到期日，仍检查创建时间、索引序号和签名。保留定期检查有助于及时收到撤回和更新。使用要求到期时间的旧网关时，请先升级网关。

## 官方签名发布

将 `market.local.example.json` 复制为已忽略的 `market.local.json`。在 `private_key_path` 中填写私钥文件的绝对路径、以 `~/` 开头的路径或相对于配置文件的路径。只填写路径。私钥文件应在仓库外，另做加密备份。

发布工具优先使用 `-key` 指定的路径，其次是 `MARKET_KEY`、本地配置和默认路径 `~/.config/mytoken-plugins/release-v1.key`。可用 `MARKET_CONFIG` 或 `-config` 指定配置文件。调用 `keygen` 仍需显式传入全新的路径。

```sh
make market-check
make market-build
make market-sign         # 本地检查已构建归档并生成签名索引，不上传
# 从经过审核且已推送的 main 发布
make market-release MARKET_TAG=market-YYYY.MM.DD.N
```

`make market-release` 默认增量构建。已有同一提交审核过的归档时可执行 `bash scripts/release/publish-market.sh publish market-YYYY.MM.DD.N`。归档目录由 `MARKET_DIST` 指定，构建会清理其中的旧归档，请使用专用目录。本机发布需要已登录 GitHub CLI 和仓库发行权限。发布脚本检查 main 的提交、清单、可执行文件架构、签名和索引序号，推送签名快照，核对草稿中的文件摘要后公开 Release。

### GitHub Actions

普通推送和拉取请求只运行无密钥的校验与测试。`plugin-market` 发布环境只允许 `main` 分支和 `publish-market-*` 标签，环境密钥 `PLUGIN_MARKET_SEED` 必须匹配 `market.pub`。仅签名任务使用该环境和具有本仓库内容写权限的 GitHub 令牌。请确认分支策略允许发布任务提交两个签名快照文件。

在 main 手动运行 **Publish plugin market**，或给当前 main 提交推送 `publish-market-YYYY.MM.DD.N` 标签。产出的 Release 标签为 `market-YYYY.MM.DD.N`。构建任务运行全套测试，上传新归档、模块清单和 SHA256SUMS。签名任务在新工作区核对摘要，独立计算构建计划并重新检查归档，签名发布后输出 `next-embedded-snapshot`。客户端维护者可使用此快照或发布后的仓库目录执行 `make sync-market MARKET_DIR=/path/to/snapshot`，无需重新签名。每个发行版本只使用一种发布方式。
