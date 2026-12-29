# 词渡 · myToken 插件市场

本仓库维护 30 个官方插件的源码、Go SDK、市场清单、投稿审核和跨平台打包发布工具。克隆本仓库即可独立构建和测试插件。使用词渡客户端可以在「插件中心」浏览、审阅权限和安装，无需手动运行下载的程序。

- [最新插件包](https://github.com/wfu-work/mytoken-plugins/releases/latest)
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
make market-build         # 六个平台的归档，默认输出到 build/market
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

## 使用私有仓库或镜像

工具使用 Go 1.27.3，构建环境设置 `CGO_ENABLED=0`。在独立工作区内准备审核过的完整清单 `registry/<id>/listing.json` 和目标平台的归档，归档命名为 `<id>-<version>-<os>-<arch>.mtpkg`。每个 tar.gz 只含 manifest.json 与清单指定的入口文件。Windows Sidecar 的入口带 .exe。

```sh
export CGO_ENABLED=0
go run . keygen -key "$HOME/my-market.key" -pub private.pub
go run . review -registry registry
go run . build -registry registry -key "$HOME/my-market.key" -pub private.pub -dir dist -targets linux/amd64,windows/amd64
go run . verify -dir dist -pub private.pub
```

把 dist 中的 index.json、index.json.sig 和对应归档放到同一 HTTPS 路径，在词渡插件源中添加私有源，填写 index.json 地址和 private.pub 中的公钥，可选 Bearer 凭证。内网地址需要网关允许私有地址。镜像只需复制官方发行版中的索引、签名和安装包，客户端使用官方公钥并在镜像索引同目录查找包。保管好签名种子，绝不能提交到 Git 或分发给客户端。

## 维护与验证

构建阶段执行 `go run . check-packages -dir build/market`，逐包校验目标平台、可执行文件格式、架构和清单。这个命令无需私钥，也不会写入索引。索引采用 UTF-8 JSON，schema 为 1。index.json.sig 是对原始文件字节的 Ed25519 签名，十六进制编码。索引内每个目标同时声明文件名、字节数、SHA-256 和完整归档的 Ed25519 签名。不要重新格式化已签名的 JSON。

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

`make market-release` 会重新构建。已有审核过的归档时可执行 `bash scripts/release/publish-market.sh publish market-YYYY.MM.DD.N`。归档目录由 `MARKET_DIST` 指定，构建会清理其中的旧归档，请使用专用目录。本机发布需要已登录 GitHub CLI 和仓库发行权限。发布脚本检查 main 的提交、清单、可执行文件架构、签名和索引序号，推送签名快照，核对草稿中的文件摘要后公开 Release。

### GitHub Actions

普通推送和拉取请求只运行无密钥的校验与测试。`plugin-market` 发布环境只允许 `main` 分支和 `publish-market-*` 标签，环境密钥 `PLUGIN_MARKET_SEED` 必须匹配 `market.pub`。仅签名任务使用该环境和具有本仓库内容写权限的 GitHub 令牌。请确认分支策略允许发布任务提交两个签名快照文件。

在 main 手动运行 **Publish plugin market**，或给当前 main 提交推送 `publish-market-YYYY.MM.DD.N` 标签。产出的 Release 标签为 `market-YYYY.MM.DD.N`。构建任务运行测试，检查六个平台的归档并上传归档和 SHA256SUMS。签名任务在新工作区核对摘要，重新检查清单与归档后签名并发布，输出 `next-embedded-snapshot`。客户端维护者可使用此快照或发布后的仓库目录执行 `make sync-market MARKET_DIR=/path/to/snapshot`，无需重新签名。每个发行版本只使用一种发布方式。
