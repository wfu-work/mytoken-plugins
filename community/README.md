# 已审核的社区插件

每个插件放在 `community/<id>/listing.json`。完整清单沿用[投稿格式](../submissions/README.md)，需要 HTTPS 源码仓库地址和固定的提交号。第三方插件不能使用 `mytoken-` 前缀或自行设为推荐项。

审核前的清单留在 [submissions](../submissions)，不会进入发布索引。官方构建只编译 [plugins](../plugins) 下的模块，绝不自动拉取或执行社区代码。

收录社区插件时，在独立环境构建并审核各平台的归档。将审核过的归档和官方包放入同一发布目录，执行 `go run . check-packages -dir build/market` 检查整套文件，再按[发布说明](../README.md#官方签名发布)发布已有归档。缺少任何已收录插件的目标包都会阻止发布。
