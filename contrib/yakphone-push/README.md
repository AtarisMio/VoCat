# YakPhone 自建推送的短信提醒和多设备投递

[`native-alert.patch`](native-alert.patch) 适用于 [yakphone-push 指定版本](https://github.com/HaoQiUK/yakphone-push/tree/e03d45d7d6c02a68369a6b572f7c9845497ac836) 的 Go 服务，沿用上游 [MIT 许可证](LICENSE)。

`POST /v1/alert` 使用原有的 Bearer 鉴权、并发限制和 `message.alert_token`。请求的 `Content-Type` 为 `application/json`，请求体最多 16 KiB。支持两种提醒。

| 请求体 | 通知内容 |
| --- | --- |
| `{}` | 固定提醒「收到新短信，请打开 Yak 查看。」 |
| `{"title":"卡 A · Alice","body":"周五见"}` | 标题与正文预览。两项均需提供非空白字符串，每项只能出现一次，不接受其他字段。 |

**预览会将标题和短信内容发给 APNs。** 即使启用了 `encrypt_payload`，普通系统通知也不使用 Yak 的 `push_secret` 加密。请仅通过回环地址或 HTTPS 连接中继，关闭代理的请求体日志。需要隐藏验证码等敏感内容时，请使用固定提醒。

中继只发送 `aps.alert.title`、`aps.alert.body` 和 `aps.sound`，不添加 Yak 消息字段或合并通知的标识。标题限制为 256 个 UTF-8 字节，完整 APNs JSON 限制为 4096 字节。超长标题或正文会在字符边界截短并加上省略号。VoCat 通过收件分机的 SIP MESSAGE 投递完整短信，通知预览不参与会话归类。`/v1/message` 和 `/v1/call` 行为不变。

升级时先更新中继，再在 VoCat 中开启正文预览或多设备推送。旧版中继仅接受 `{}`，对预览请求会返回 HTTP 400。

## 指定接收设备

在中继进程的环境中设置 `VOCAT_YAK_RECEIVERS_FILE`，指向 VoCat 管理的接收设备 JSON 文件。使用中继进程能读取的绝对路径。如果使用容器，请挂载文件所在的私有目录，以便中继能看到原子替换后的新文件。中继每次打开注册表时要求文件权限为 `0600`、大小不超过 128 KiB 且文件本身不是符号链接。更改环境变量后重启中继。后续替换接收设备文件无需重启。

保留 `conf/config.yml` 中的生产环境设置和相应的来电、消息通道。VoCat 为每台目标设备分别提交请求。两个接口沿用原有的 Bearer 鉴权、并发限制和 JSON 请求体格式。

| 接口 | 请求体 | 投递方式 |
| --- | --- | --- |
| `POST /v2/call` | 同 `/v1/call` | 用所选设备的 `push_secret` 加密来电载荷，发往该设备的 VoIP Token |
| `POST /v2/alert` | 同 `/v1/alert` | 用所选设备的 `alert_token` 发送普通通知，遵循上文的预览隐私说明 |

每个请求都要带上以下两个请求头，每项只能出现一次。

- `X-VoCat-Receiver` 填入 `devices[].id`，取值为 `primary` 或 32 位小写十六进制标识。
- `X-VoCat-Revision` 填入注册表顶层的 `revision`，为 32 位小写十六进制版本号。

中继每次请求都重新读取注册表，核对版本、设备、通道开关以及生产环境凭据。注册表不可用、设备标识缺失或重复、版本过期或通道未开启时，投递失败，不会转投默认设备。成功获得 APNs 响应时只返回状态码。没有 `/v2/message` 接口，短信会话的收件分机仍由 SIP 路由决定。

仅允许受信任的 VoCat 进程访问推送中继。公网回调应由 VoCat 单独处理，请勿将中继、设备注册表或管理接口暴露到公网。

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
