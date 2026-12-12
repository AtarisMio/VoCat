# 在 Yak Phone 接听 VoCat 来电

VoCat 可以为一台设备提供一个局域网 SIP 分机。YakPhone 接听后，VoCat 才接通运营商来电并桥接双向语音。来电方取消时，YakPhone 会停止振铃。

EC20 的普通蜂窝来电使用模块的 USB 声卡。VoWiFi 来电使用已注册的 IMS 语音，运营商线路需要提供 G.711 PCMA 或 PCMU。蜂窝来电只能由一个客户端接听，网页或 YakPhone 先接通后，另一端会结束振铃。

## 启用

保留 VoCat 的 host 网络、设备映射和数据卷，在启动 VoCat 时设置以下环境变量。地址示例对应路由器 192.168.50.1。

| 变量 | 值 |
| --- | --- |
| `VOCAT_SIP_LISTEN` | `192.168.50.1:5061` |
| `VOCAT_SIP_LAN` | `192.168.50.0/24` |
| `VOCAT_SIP_DEVICE` | `ec20`，VoCat 里的设备 ID |
| `VOCAT_SIP_EXTENSION` | `6001` |
| `VOCAT_SIP_CELLULAR_ENABLED` | `1` 开启普通蜂窝来电桥接 |
| `VOCAT_SIP_TRANSPORT` | `tls`，同时要求客户端证书和 SDES-SRTP |
| `VOCAT_SIP_TLS_CERT_FILE` | 服务端完整证书链的路径 |
| `VOCAT_SIP_TLS_KEY_FILE` | 服务端私钥的路径 |
| `VOCAT_SIP_TLS_CLIENT_CA_FILE` | 用于校验 YakPhone 客户端证书的专用 CA |
| `VOCAT_SIP_TLS_SERVER_NAME` | `sip.example.net` |
| `VOCAT_SIP_HA1` | 可用 32 位十六进制 MD5 校验值代替明文，输入格式为 `分机:VoCat:随机密码` |
| `VOCAT_SIP_PASSWORD` | 随机分机密码，至少 16 字节。仅在未设置 `VOCAT_SIP_HA1` 时使用 |
| `VOCAT_YAK_PUSH_TOKEN` | 可选。Yak Phone Pro 里的 Push Token，用于通过 Yak 官方中继唤醒 iPhone |
| `VOCAT_YAK_PUSH_URL` | 可选。自建 YakPhone Push 服务地址，例如 `http://127.0.0.1:8787` |
| `VOCAT_YAK_PUSH_API_KEY_FILE` | 自建推送服务 API 密钥的文件路径 |
| `VOCAT_YAK_PUSH_SETTINGS_DIR` | 可选。启用网页配置，与本机中继的管理进程共享此绝对目录，权限设为 `0700` |
| `VOCAT_YAK_SMS_ENABLED` | `1` 将配置设备的新短信推到自建服务 |

手机需要能访问 SIP 服务使用的同一 IPv4 局域网。TLS 模式只监听 TCP，媒体通过 UDP 传输 SRTP。旧部署可以用 `VOCAT_SIP_TRANSPORT=udp` 在局域网运行明文 SIP 和 RTP。客户端证书的签发 CA 与服务端证书链相互独立。

## Yak Phone

在设置的账号页面新建 SIP 账号。服务器填写 `sip.example.net`，端口填写 `5061`，传输选择 TLS。用户名和认证用户名均填 `6001`，密码填分机密码。在该账号选用其客户端证书及私钥，加密选择 SDES-SRTP，音频启用 PCMA 和 PCMU。

先保持 YakPhone 前台运行，确认账号已注册。用另一部电话拨打 SIM 的号码，验证响铃、接听、双方语音和挂断。

## 自建推送

网页配置依赖本机的 Yak 推送中继及其管理进程。管理进程监听 `VOCAT_YAK_PUSH_SETTINGS_DIR` 中的 `device.json`，使用其中的 `config` 和开关配置中继，再向同目录写入 `status.json`。VoCat 仅接受与 `device.json` 的 `revision` 一致的状态。中继可用时写入 `state` 为 `ready`，配置失败时写入 `error`。这两个文件应留在该私有目录内。

在 YakPhone 的通知设置里启用自建推送并复制导出的完整 JSON。通过 HTTPS 打开 VoCat，进入「系统设置 → YakPhone 自建推送」，粘贴配置，按需开启「来电唤醒」和「短信提醒」，然后保存。更改开关时，输入框留空会继续使用已保存的配置。两个开关都关闭时，VoCat 停止推送。

页面会显示脱敏后的已保存配置。推送就绪后，可以发送一条固定的测试消息，或呼叫本机 SIP 分机。接听测试电话后会听到短提示音，测试会自动挂断。

VoIP 令牌用于来电唤醒，`alert_token` 用于短信提醒。在中继配置中启用 `encrypt_payload` 后，中继使用 `push_secret` 加密推送载荷。可以用锁屏 iPhone 分别验证来电与短信。被唤醒后，YakPhone 仍需经过局域网或 VPN 注册 SIP。[YakPhone Push 官方项目](https://github.com/HaoQiUK/yakphone-push)
