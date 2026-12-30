# 连接 myAPI

`mytoken-myapi-connector` 在 myToken 管理员的扩展菜单中提供一个原生 Meso SDUI 页面。它只申请 `ui.slot` 权限，负责展示分组密钥选项、模型范围、接收账号、配对码、连接状态及额度摘要。插件不持久化设置，拿不到本机密钥、设备令牌、上游凭据或请求正文。

需要搭配支持 M5 的 myToken 宿主与 myAPI 的设备接入插件。宿主校验管理员身份、官方来源或本机构建摘要，按照授权的专用单组密钥发起出站连接。默认只允许本人调用。详细的本地包安装、受控共享条件、暂停和解绑步骤见 myToken 仓库中的 `docs/myapi-link.md`。

```sh
CGO_ENABLED=0 go test ./...
```

单独启动插件不会建立设备连接。配对、网关和断线恢复的测试位于 myToken 的 `internal/app` 及 `internal/app/myapilink`。
