# myToken Go 插件 SDK

模块路径为 `mytoken.dev/sdk/plugin-go`，使用 Go 1.27.3 和 [MIT 许可](LICENSE)。[sidecar](sidecar) 实现标准输入输出上的 RPC，[sdui](sdui) 构造声明式界面，[plugintest](plugintest) 在测试进程中模拟宿主。接口和权限见[版本化能力说明](CAPABILITIES.md)与 [Schema](../schema)。

## 从源码开发

克隆本仓库并在插件模块的 go.mod 中指定本地 SDK。下例适用于 `official/<模块名>/`，外部项目请将相对路径改为自己的 SDK 目录。

```go
require mytoken.dev/sdk/plugin-go v0.0.0

replace mytoken.dev/sdk/plugin-go => ../../sdk/plugin-go
```

在本目录运行 `CGO_ENABLED=0 go test ./...`。可以参考 [Codex CLI 适配器](../../official/provider-codex-cli) 的入口、探测、SDUI 和测试，或从 [API 文档插件](../../official/api-docs) 了解 HTTP 路由。
