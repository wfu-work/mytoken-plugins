# 投稿样例

将 JSON 保存到 submissions/example-helper/listing.json，替换示例地址和提交号，插件包里的 manifest.json 必须与 manifest 一致。

```json
{
  "repository": "https://github.com/example/example-helper",
  "commit": "0123456789abcdef0123456789abcdef01234567",
  "category": "developer",
  "manifest": {
    "id": "example-helper",
    "name": "Example Helper",
    "author": "Example",
    "version": "1.0.0",
    "min_host_version": "0.1.0",
    "runtime": "sidecar",
    "entrypoint": "example-helper",
    "description_zh": "示例插件",
    "description_en": "Example plugin",
    "permissions": []
  },
  "history": [{"version":"1.0.0","notes":"首次发布"}]
}
```

分类可选 provider、developer、governance、commerce。第三方不能自行设置 featured 或 artifacts。
