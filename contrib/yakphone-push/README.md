# YakPhone 自建推送的短信提醒

[`native-alert.patch`](native-alert.patch) 适用于 [yakphone-push 指定版本](https://github.com/HaoQiUK/yakphone-push/tree/e03d45d7d6c02a68369a6b572f7c9845497ac836) 的 Go 服务，沿用上游 [MIT 许可证](LICENSE)。

`POST /v1/alert` 使用原有的 Bearer 鉴权、并发限制和 `message.alert_token`。请求的 `Content-Type` 为 `application/json`，请求体最多 16 KiB。支持两种提醒。

| 请求体 | 通知内容 |
| --- | --- |
| `{}` | 固定提醒「收到新短信，请打开 Yak 查看。」 |
| `{"title":"卡 A · Alice","body":"周五见"}` | 标题与正文预览。两项均需提供非空白字符串，每项只能出现一次，不接受其他字段。 |

**预览会将标题和短信内容发给 APNs。** 即使启用了 `encrypt_payload`，普通系统通知也不使用 Yak 的 `push_secret` 加密。请仅通过回环地址或 HTTPS 连接中继，关闭代理的请求体日志。需要隐藏验证码等敏感内容时，请使用固定提醒。

中继只发送 `aps.alert.title`、`aps.alert.body` 和 `aps.sound`，不添加 Yak 消息字段或合并通知的标识。标题限制为 256 个 UTF-8 字节，完整 APNs JSON 限制为 4096 字节。超长标题或正文会在字符边界截短并加上省略号。VoCat 通过收件分机的 SIP MESSAGE 投递完整短信，通知预览不参与会话归类。`/v1/message` 和 `/v1/call` 行为不变。

升级时先更新中继，再在 VoCat 中开启正文预览。旧版中继仅接受 `{}`，对预览请求会返回 HTTP 400。

## 构建 Linux x86-64 版本

在 VoCat 根目录执行，需 Git 和 Go 1.22 或更高版本。

```sh
set -eu
patch_file="$PWD/contrib/yakphone-push/native-alert.patch"
build_dir="$(mktemp -d)"
git clone https://github.com/HaoQiUK/yakphone-push.git "$build_dir/yakphone-push"
cd "$build_dir/yakphone-push"
git checkout --detach e03d45d7d6c02a68369a6b572f7c9845497ac836
git apply --check "$patch_file"
git apply "$patch_file"
cd go
go test -count=1 ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o yakphone-server ./server
printf '%s\n' "$PWD/yakphone-server"
```

已有上游副本和依赖缓存时，可将克隆地址替换为本地仓库路径，并设置 `GOPROXY=off` 离线验证。新增测试使用本地模拟的 APNs 传输层，检查推送内容、目标和请求拒绝条件。部署时保留可执行文件相对路径下的 `../conf/config.yml` 和 `../conf/server.yml`，重启服务加载新版本。
