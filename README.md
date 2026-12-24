# 词渡 · myToken 插件市场

这里维护公开的插件清单、版本记录、投稿审核和静态市场生成器。官方原生插件的可执行包由发布流程分平台构建。使用词渡客户端可以在「插件中心」浏览、审阅权限和安装，无需手动运行下载的程序。

- [最新插件包](https://github.com/wfu-work/mytoken-plugins/releases/latest)
- [稳定市场索引](https://github.com/wfu-work/mytoken-plugins/releases/latest/download/index.json) 和 [索引签名](https://github.com/wfu-work/mytoken-plugins/releases/latest/download/index.json.sig)
- [官方公钥](market.pub) · [收录清单](plugins) · [开发者投稿](CONTRIBUTING.md)

## 使用私有仓库或镜像

工具使用 Go 1.27.3，构建环境设置 `CGO_ENABLED=0`。在独立工作区内准备审核过的 `plugins/<id>/listing.json` 和目标平台的归档，归档命名为 `<id>-<version>-<os>-<arch>.mtpkg`。每个 tar.gz 只含 manifest.json 与清单指定的入口文件。Windows Sidecar 的入口带 .exe。

```sh
export CGO_ENABLED=0
go run . keygen -key "$HOME/my-market.key" -pub private.pub
go run . review
go run . build -key "$HOME/my-market.key" -pub private.pub -dir dist -targets linux/amd64,windows/amd64
go run . verify -dir dist -pub private.pub
```

把 dist 中的 index.json、index.json.sig 和对应归档放到同一 HTTPS 路径，在词渡插件源中添加私有源，填写 index.json 地址和 private.pub 中的公钥，可选 Bearer 凭证。内网地址需要网关允许私有地址。镜像只需复制官方发行版中的索引、签名和安装包，客户端使用官方公钥并在镜像索引同目录查找包。保管好签名种子，绝不能提交到 Git 或分发给客户端。

## 维护与验证

清单按插件 ID 分目录管理。发布前校验目录和所有目标的可执行文件格式、架构及清单一致性。索引采用 UTF-8 JSON，schema 为 1。index.json.sig 是对原始文件字节的 Ed25519 签名，十六进制编码。索引内每个目标同时声明文件名、字节数、SHA-256 和完整归档的 Ed25519 签名。不要重新格式化已签名的 JSON。

```sh
export CGO_ENABLED=0
go vet ./...
go test ./...
go run . review
go run . review -registry submissions
go run . verify -dir . -index-only
```

首次信任从客户端内置公钥或独立渠道取得。新索引不再写入 `expires_at`，无需按期重新发布。新版网关和发布工具验证旧索引的原始签名，忽略旧的到期日，仍检查创建时间、索引序号和签名。保留定期检查有助于及时收到撤回和更新。使用要求到期时间的旧网关时，请先升级网关。

### 自动签名发布

将 `market.local.example.json` 复制为已忽略的 `market.local.json`。在 `private_key_path` 中填写私钥文件的绝对路径、以 `~/` 开头的路径或相对于配置文件的路径。只填写路径。私钥文件应在仓库外，另做加密备份。

发布工具优先使用 `-key` 指定的路径，其次是 `MARKET_KEY`、本地配置和默认路径 `~/.config/mytoken-plugins/release-v1.key`。可用 `MARKET_CONFIG` 或 `-config` 指定配置文件。调用 `keygen` 仍需显式传入全新的路径。

```sh
export CGO_ENABLED=0
go run . check-key
# 在受信环境中，用新的标签和已审核的归档目录发布
bash publish.sh market-YYYY.MM.DD.N /absolute/path/to/archives
```

执行发布前需要审核全部清单并推送到 main。发布脚本检查密钥和公钥是否配对，验证新索引序号递增，签署各平台的归档和索引，创建 GitHub 草稿并核对所有文件摘要，全部一致后才设为正式版。旧版第三个路径参数仍可用。GitHub CLI 需要目标仓库的发行权限。不要把密钥放进公开仓库或投稿流程。
