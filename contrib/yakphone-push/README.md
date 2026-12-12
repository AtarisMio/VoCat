# YakPhone 自建推送的短信提醒

[`native-alert.patch`](native-alert.patch) 适用于 [yakphone-push 指定版本](https://github.com/HaoQiUK/yakphone-push/tree/e03d45d7d6c02a68369a6b572f7c9845497ac836) 的 Go 服务，沿用上游 [MIT 许可证](LICENSE)。

`POST /v1/alert` 使用原有的 Bearer 鉴权、并发限制和 `message.alert_token`。请求类型为 `application/json`，请求体仅接受 `{}`。即使启用了消息加密，此接口也只发送固定的系统提醒「收到新短信，请打开 Yak 查看。」提醒不含号码、账户、短信正文或 Yak 消息字段。短信内容由 VoCat 通过对应分机的 SIP MESSAGE 投递。`/v1/message` 和 `/v1/call` 行为不变。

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
