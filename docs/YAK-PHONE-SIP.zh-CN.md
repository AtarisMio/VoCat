# 用 Yak Phone 接听和拨打 VoCat 电话

每台设备可绑定一个独立的局域网 SIP 分机。所有分机共用一个监听端口、一套 TLS 和 mTLS 证书以及相同的媒体加密策略。YakPhone 接听后，VoCat 才接通运营商来电并桥接双向语音。来电方取消时，YakPhone 会停止振铃。

EC20 的普通蜂窝来电使用模块的 USB 声卡。VoWiFi 来电使用已注册的 IMS 语音，运营商线路需要提供 G.711 PCMA 或 PCMU。蜂窝来电只能由一个客户端接听，网页或 YakPhone 先接通后，另一端会结束振铃。

## 首次配置（原生进程、systemd 或容器）

1. 启动 VoCat，添加通话设备。未设置 `VOCAT_SIP_LISTEN` 时，VoCat 默认不监听 SIP 端口，可直接用网页创建分机，无需 Docker 或预设分机密码。
2. 使用 HTTPS 登录管理页。直接运行二进制或通过 systemd 启动时，可在 `VOCAT_CONFIG` 指向的 JSON 配置文件里加入 `"self_signed_https": true`，重启后用原端口访问 HTTPS。这项配置不需要开发者模式。请先通过可信渠道核对、信任数据目录中的 `tls/selfsigned.crt`。已有 HTTPS 反向代理时，也可由代理终止 TLS，设置 `VOCAT_SIP_HTTPS_PROXY_IP` 为直接连接 VoCat 的内网或回环代理 IP，让代理覆盖写入 `X-Forwarded-Proto: https`。
3. 进入「设备管理 → 选择设备 → 配置 → SIP 分机」。首次配置时填写本机监听 IP、允许的内网网段、SIP 服务器域名、端口、分机号和密码。例如将 `192.168.50.1`、`192.168.50.0/24`、`sip.example.net` 和 `5061` 用于同一台主机。服务器域名留空时，服务端证书须包含监听 IP。
4. 共享服务最初停用，默认选择 TLS、mTLS 和 SDES-SRTP。进入「系统设置 → SIP」，完成下面的证书配置后，打开「启用 SIP 服务」并保存。网页创建的服务可在停用时修改网段和域名。可用 `VOCAT_SIP_CELLULAR_ENABLED=0` 关闭蜂窝通话桥接。
5. 在每台设备的配置里填写不同的分机号和独立密码，打开「启用分机」，单独保存分机设置。需要通过这台设备拨打蜂窝电话时，再打开该分机的外拨权限。

## TLS / mTLS 证书管理

在「SIP 分机 → TLS / mTLS 证书管理」核对服务端证书与客户端 CA 的主题、签发者、到期时间和 SHA-256 指纹。管理网页的 HTTPS 和 SIP TLS 使用独立的配置。

1. 用「导入服务端证书」上传 PEM 完整链（叶证书在前）和匹配的未加密私钥。证书应覆盖 YakPhone 连接时使用的域名或 IP，手机需要信任签发机构。
2. 用「生成本地 CA」创建一个有效期五年的专用客户端 CA，或用「导入客户端 CA」上传一个或多个可信的 PEM CA 证书。只上传公钥证书时，VoCat 可以验证外部签发的客户端证书。如需 VoCat 代为签发，可一并提供匹配的专用 CA 私钥。请勿上传其他用途的根 CA 私钥。
3. 点「签发客户端证书」，输入独立的导出密码，然后「签发并下载 .p12」。导出密码为 12 至 128 个 UTF-8 字节，不能含换行、空字符或超出基本多文种平面的字符。证书有效期最多 365 天，且不超过 CA 剩余有效期。每次签发都会生成新密钥，VoCat 不保留导出密码或客户端私钥。请在 YakPhone 导入文件并选择对应身份。

新增客户端证书不会撤销旧证书。替换客户端 CA 会改变整个分机的信任范围。轮换期间如需保留旧设备，可上传含新旧两个 CA 的证书包。移除旧 CA 后，仍用旧 CA 证书的设备将无法注册。更改监听配置时请避开通话，正在使用的证书缺失或校验失败时，VoCat 会拒绝应用。

网页导入的服务端和 CA 私钥及本机生成的 CA 私钥保存在 VoCat 数据库的敏感设置中，未单独加密。请限制数据目录和备份的访问权限。页面不会回显这些私钥。只读证书文件仍可作为默认配置，网页导入优先。恢复默认后会重新使用文件。没有默认文件时，请先停用分机，再移除必需的证书。

## 可选的预配置方式

已有环境变量配置时，VoCat 仍使用原来的设备、监听 IP 和允许的网段。原生进程可直接指定主机上的文件，容器中指定容器可读的路径。使用 Docker 时需保留网络、设备映射和持久数据卷。以下示例使用路由器 `192.168.50.1`。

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
| `VOCAT_SIP_TLS_CLIENT_CA_KEY_FILE` | 可选。匹配专用 CA 的只读私钥文件，仅在需要网页签发客户端证书时提供 |
| `VOCAT_SIP_TLS_SERVER_NAME` | `sip.example.net` |
| `VOCAT_SIP_HA1` | 可用 32 位十六进制 MD5 校验值代替明文，输入格式为 `分机:VoCat:随机密码` |
| `VOCAT_SIP_PASSWORD` | 随机分机密码，至少 16 字节。仅在未设置 `VOCAT_SIP_HA1` 时使用 |
| `VOCAT_YAK_PUSH_TOKEN` | 可选。Yak Phone Pro 里的 Push Token，用于通过 Yak 官方中继唤醒 iPhone |
| `VOCAT_YAK_PUSH_URL` | 可选。自建 YakPhone Push 服务地址，例如 `http://127.0.0.1:8787` |
| `VOCAT_YAK_PUSH_API_KEY_FILE` | 自建推送服务 API 密钥的文件路径 |
| `VOCAT_YAK_PUSH_SETTINGS_DIR` | 可选。启用网页配置，与本机中继的管理进程共享此绝对目录，权限设为 `0700` |
| `VOCAT_YAK_SMS_ENABLED` | `1` 将配置设备的新短信推到自建服务 |

手机需要能访问 SIP 服务使用的同一 IPv4 局域网。TLS 模式只监听 TCP，媒体通过 UDP 传输 SRTP。旧部署可以用 `VOCAT_SIP_TRANSPORT=udp` 在局域网运行明文 SIP 和 RTP。客户端证书的签发 CA 与服务端证书链相互独立。

## 管理分机与共享设置

通过 HTTPS 登录 VoCat，在「系统设置 → SIP 分机」查看分机注册状态和 YakPhone 连接参数。分机设置保存到数据库，重启后继续使用。使用文件形式的服务端证书时，新连接会读取最新文件，适用于自动续期。上传自定义服务端证书会覆盖文件来源，直到恢复默认。

端口、传输协议和证书在系统设置中统一修改。各设备的配置页可以单独启停分机、控制外拨、修改分机号和密码。分机号不变时，密码留空会沿用现有密码。修改分机号时需重新输入密码，长度为 16 至 256 字节。VoCat 只保存 SIP Digest 校验值。修改后请同步更新 YakPhone 的账号配置并重新注册。正在通话时请等通话结束再保存。

TLS 模式可分别设置双向认证（mTLS）和媒体加密（SDES-SRTP）。开启 mTLS 时，客户端须支持 TLS 1.3，提供受信任的证书，并通过分机密码认证。握手不会列出受信任的客户端 CA，请在 YakPhone 中明确选用对应的客户端证书。端口、服务器证书和未加密的 SNI 仍可能透露服务信息。关闭 SRTP 会使通话音频以明文传输。UDP 模式使用明文 SIP 和 RTP。

## Yak Phone

在设置的账号页面新建 SIP 账号。服务器填写 `sip.example.net`，端口填写 `5061`，传输选择 TLS。用户名和认证用户名均填 `6001`，密码填分机密码。开启 mTLS 时，请在账号中选择带私钥的客户端证书。音频启用 PCMA 和 PCMU。

VoCat 开启「媒体加密 (SDES-SRTP)」时，在 YakPhone 的媒体加密选项中选 **SDES**（部分版本显示为 **SDES-SRTP**）。DTLS-SRTP 和 ZRTP 使用不同的密钥协商方式。SIP 传输仍选 TLS。

例如三台设备使用 `6001`、`6002`、`6003`，在 YakPhone 里添加三个账号，只更改用户名、认证用户名和各自的密码。可共用同一份客户端证书。每个分机只接收其绑定设备的电话。外拨时选择相应账号，VoCat 仅使用该设备，不会切换到其他 SIM。当前整个 SIP 服务同时支持一路通话。

先保持 YakPhone 前台运行，确认账号已注册。用另一部电话拨打 SIM 的号码，验证响铃、接听、双方语音和挂断。

## 自建推送

网页配置依赖本机的 Yak 推送中继及其管理进程。管理进程监听 `VOCAT_YAK_PUSH_SETTINGS_DIR` 中的 `device.json`，使用其中的 `config` 和开关配置中继，再向同目录写入 `status.json`。VoCat 仅接受与 `device.json` 的 `revision` 一致的状态。中继可用时写入 `state` 为 `ready`，配置失败时写入 `error`。这两个文件应留在该私有目录内。

在 YakPhone 的通知设置里启用自建推送并复制导出的完整 JSON。通过 HTTPS 打开 VoCat，进入「系统设置 → YakPhone 自建推送」，粘贴配置，按需开启「来电唤醒」和「短信提醒」，然后保存。更改开关时，输入框留空会继续使用已保存的配置。两个开关都关闭时，VoCat 停止推送。

页面会显示脱敏后的已保存配置。推送就绪后，可以发送一条固定的测试消息，或选择一个已启用的 SIP 分机进行测试呼叫。接听测试电话后会听到短提示音，测试会自动挂断。

各分机共用同一部 YakPhone 的推送配置。开启短信提醒后，启用的分机会把新收到的完整短信转发给该手机，正文开头标明设备和分机号，例如 `[Modem B · 6002]`。停用的分机不转发，历史短信不补发。VoIP 令牌用于来电唤醒，`alert_token` 用于短信提醒。在中继配置中启用 `encrypt_payload` 后，中继使用 `push_secret` 加密推送载荷。可以用锁屏 iPhone 分别验证来电与短信。被唤醒后，YakPhone 仍需经过局域网或 VPN 注册 SIP。[YakPhone Push 官方项目](https://github.com/HaoQiUK/yakphone-push)
