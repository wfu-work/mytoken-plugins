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

首次信任从客户端内置公钥或独立渠道取得。发布维护者应在 90 天有效期前刷新索引。私有源码构建环境可调用 `bash publish.sh <新标签> <全量归档目录> <签名种子路径>`。它会生成新索引并在 GitHub 创建草稿，核对后发布。已发布版本不可覆盖。发布前需审核所有内容，GitHub CLI 需要目标仓库的发行权限。
