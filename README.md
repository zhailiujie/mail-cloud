# mail-cloud

`mail-cloud` 是一个面向 Windows 和 Linux 的轻量邮件接收 Web 服务。程序使用短连接拉取 IMAP 邮件，空闲时不维持账号长连接；Web 控制台、静态资源和数据库能力都包含在单个二进制中。

## 当前能力

- Gmail、Outlook / Hotmail、QQ、163 和通用 IMAP 账号管理
- Gmail 应用密码、QQ/163 授权码、通用 IMAP 密码以及 Microsoft OAuth2 设备码认证
- 单账号或全部账号手动刷新
- 可关闭的低频后台轮询，默认间隔 10 分钟
- 全局并发限制，默认 3，最大 8
- SQLite 本地存储和 UID 增量同步
- 首次仅同步最近 24 小时内、不超过配置上限的邮件，并按小批次连续完成
- 网络和代理异常使用带抖动的指数退避，手动刷新仍可立即重试
- 单封邮件按正文设置限制下载，避免附件或超大邮件占用过多内存
- 附件按需从 IMAP 下载，单文件最大 25 MB，不写入本地数据库
- XChaCha20-Poly1305 加密账号凭据、邮件主题、正文和验证码
- 安全清洗后的邮件正文视图，远程图片默认直接显示
- 验证码候选提取
- SOCKS5 代理，支持全局默认和账号级继承、指定代理、强制直连
- 管理员登录、CSRF 防护、登录限流、亮色与暗色主题
- `/mail/healthz` 健康检查

当前不包含 Gmail OAuth2、SMTP 回复和转发。

## 运行要求

- 直接运行现成二进制时不需要 Go、Docker、Redis 或外部数据库
- 从源码构建需要 Go 1.26.5 或更高版本

## Windows

Windows 只保留一个脚本：`scripts\windows\mail-cloud.bat`。

```bat
scripts\windows\mail-cloud.bat
scripts\windows\mail-cloud.bat build
scripts\windows\mail-cloud.bat stop
scripts\windows\mail-cloud.bat build-linux
```

| 参数 | 作用 |
| --- | --- |
| 无参数或 `run` | 启动服务；缺少 `mailCloud.exe` 时自动构建 |
| `build` | 构建 `mailCloud.exe` |
| `stop` | 只停止由当前项目目录启动的实例 |
| `build-linux` | 交叉编译 `dist\mail-cloud-linux` |

脚本输出使用英文，以避免 Windows 默认控制台代码页造成乱码；Web 界面仍为中文。

## Linux

Linux 只保留一个脚本：`scripts/linux/mail-cloud.sh`。

```bash
chmod +x scripts/linux/mail-cloud.sh
./scripts/linux/mail-cloud.sh
./scripts/linux/mail-cloud.sh build
./scripts/linux/mail-cloud.sh stop
```

无参数时启动服务。也可以在第二个参数指定配置文件：

```bash
./scripts/linux/mail-cloud.sh run /etc/mail-cloud/config.toml
```

## 配置

默认读取项目根目录的 `config.toml`。文件不存在时，程序会自动生成基础配置。

```toml
listen = "127.0.0.1:8088"
data_dir = "./data"
log_level = "info"
master_key_source = "file"
microsoft_client_id = ""
```

| 字段 | 说明 |
| --- | --- |
| `listen` | HTTP 监听地址；修改后需要重启 |
| `data_dir` | SQLite、主密钥和实例锁文件目录 |
| `log_level` | `debug`、`info`、`warn` 或 `error` |
| `master_key_source` | `file` 读取 `data/master.key`；`env` 读取 `MAIL_CLOUD_MASTER_KEY` |
| `microsoft_client_id` | Microsoft OAuth2 应用客户端 ID；不用 OAuth2 时留空 |

程序日志输出到标准输出，由控制台、systemd 或其他进程管理器接管。

## 首次使用

启动后访问 `http://127.0.0.1:8088/mail`。根地址及不带 `/mail` 前缀的旧路径不会开放：

1. 设置管理员密码。
2. 添加邮箱账号并选择认证方式。
3. 使用“保存并测试连接”确认 IMAP 和代理配置。
4. 在账号页或收件箱执行刷新。
5. 在收件箱查看正文和验证码。

常用邮箱凭据：

| 邮箱 | 推荐凭据 |
| --- | --- |
| Gmail | 个人 Gmail 默认开启 IMAP；需开启两步验证并生成 16 位应用专用密码 |
| Outlook / Hotmail | Microsoft OAuth2；授权前先初始化邮箱并开启 IMAP |
| QQ | 开启 IMAP 后生成客户端授权码 |
| 163 | 开启 IMAP 后生成客户端授权码 |
| 通用 IMAP | 邮箱服务商提供的密码或授权码 |

## 数据与安全

- `data/data.db`：账号、设置、邮件和系统事件
- `data/master.key`：字段加密主密钥
- `data/instance.lock`：防止同一数据目录运行多个实例

请完整备份 `data/`。主密钥丢失后，加密凭据和邮件正文无法恢复。绑定到非本机地址前，应设置强管理员密码并通过防火墙或反向代理限制访问。

HTML 邮件会经过安全清洗并在沙箱 iframe 中展示，远程图片默认直接加载；脚本、表单和来源信息仍会被阻止。

## 健康检查

```bash
curl http://127.0.0.1:8088/mail/healthz
```

正常返回：

```text
ok
```

## 版本与 Release

项目根目录的 `VERSION` 是发布版本号，例如 `0.3.5`。代码推送到 `master` 后，GitHub Actions 会检查对应的 `v0.3.5` Release：

- Release 不存在：构建并发布 Windows amd64 EXE、Linux amd64 免环境 tar.gz 和 SHA-256 校验文件。
- Release 已存在：本次推送不重复发布。
- 需要新 Release：先修改 `VERSION`，再提交并推送。

Linux 包内的 `mail-cloud` 是静态单文件程序，解压后可直接运行：

```bash
tar -xzf mail-cloud-0.3.5-linux-amd64.tar.gz
cd mail-cloud-0.3.5-linux-amd64
./mail-cloud
```

查看程序版本：

```bash
./mail-cloud -version
```
