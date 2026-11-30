# Veilpost 后端

[English](README.md) | 简体中文

Go 1.27.4 + Gin 1.12.0。数据保存在 PostgreSQL 中，使用纯 Go 驱动 `pgx/v5`（经 `pgx/v5/stdlib` 接入 `database/sql`），支持无 CGO 构建。认证接口、节点注册与控制通道（节点设计第 1
阶段）、软件商店（内置目录与安装状态），以及证书与 DNS 服务商凭据（ACME / DNS-01）已经实现，不包含默认账号、Mock 或绕过登录的开发接口。

## 启动与创建账号

本地开发时，在仓库根目录执行 `make start`，通过 Compose 启动前后端；尚无管理员时，它会打印一次性初始化链接，用于在浏览器中创建管理员。也可以在本地终端执行 `make admin-create`
，输入账号和密码；非交互环境自动生成随机密码，账号名默认 `admin`。也可显式执行
`make admin-create GENERATE_PASSWORD=1 USERNAME=admin`。账号为 3–64 位 ASCII 字母、数字、点、下划线或连字符，密码至少 12
个字符、最多 256 个 UTF-8 字节。

管理员初始化使用 `scripts/admin-create.sh`，不依赖 Python。自动密码使用系统 `openssl rand -hex 32` 生成（64 位十六进制字符、256
位随机熵）。缺失 OpenSSL/coreutils 时识别 Linux 发行版，通过 apt-get、dnf/yum、apk、pacman 或 zypper 安装后继续；需要 root 或可用的
sudo。密码通过标准输入交给后端，保存到 Git 忽略的 `.runtime/admin-credentials/` 文本文件，目录权限 `700`、文件权限 `600`
；终端只输出文件位置。请在保存到密码管理器后删除明文文件。每次生成均使用独立文件，不覆盖已有凭据；创建失败或结果不明时保留文件，不自动重试或重置已有账号。

原生开发使用 `VPN_API_BIN=/path/veilpost-api VPN_DATA_DIR=/path/data VPN_DATABASE_PORT=PORT VPN_DATABASE_PASSWORD_FILE=/path/database-password GENERATE_PASSWORD=1 sh scripts/admin-create.sh`，
`VPN_DATA_DIR` 和数据库设置必须与运行中的服务一致（数据库端口见 `make native-status`）。可用 `VPN_CREDENTIALS_DIR` 指定密码文件目录。生产安装在其 Compose 栈中运行后端，
并用 `veilpost admin-create` 创建管理员。[安装与运维 Veilpost](../../docs/install.zh-CN.md)

在 Linux 上，在 `app/backend/` 中运行 `make dev-start` 可构建后端并在后台启动。`make dev-status` 显示实际回环端口，`make dev-logs` 查看最近的日志，`make dev-restart` 和 `make dev-stop` 分别重启和停止后端。Go 启动器与仓库根目录的 `make native-*` 共用进程记录和 `.runtime/backend-data` 数据目录（存放 `master.key`）。启动后端前，它以 Docker 容器 `veilpost-native-database` 运行 PostgreSQL，并采用生产栈的加固设置：数据保存在同名数据卷中，端口只发布在 `127.0.0.1` 上，两个密码和访问规则保存在 `.runtime/native/` 中（`0700` 目录中的 `0644` 文件）。容器和数据卷带有 `veilpost.checkout` 标签；从不接管、停止或删除其他检出目录的容器和数据卷。`dev-status` 也会报告数据库状态；`dev-stop` 删除容器并保留数据卷；若进程记录指向一个正在运行、但当前检出目录无法证明由自己启动的后端（例如其他检出目录的后端），则该进程和数据库都会继续运行。前端开发启动器会自动识别运行中的后端。

如需在前台针对某个 PostgreSQL 服务器（例如原生模式的数据库）运行后端：

```bash
VPN_ENV=development VPN_DATA_DIR=../../.runtime/backend-data VPN_DATABASE_PORT=PORT \
  VPN_DATABASE_PASSWORD_FILE=../../.runtime/native/database-password make run
```

`veilpost-api setup-token` 在尚无账号时签发首次初始化令牌，并打印初始化链接（`<origin>/setup#token=…`），链接按 `VPN_ACCESS_IP` 与 `VPN_ACCESS_PORT` 生成。令牌为 256 位，只能使用一次，15 分钟内有效，只保存 SHA-256 哈希。`--wait` 会一直运行到管理员创建成功，当前链接过期时打印新链接；`--json` 每行输出一个 JSON 事件。初始化页面通过 `POST /api/auth/setup` 创建管理员，按客户端地址限流为每 5 分钟 30 次。无论通过初始化页面还是 `admin-create` 创建任何账号，所有初始化令牌都会失效。

原生创建账号时，通过标准输入把密码交给 `bin/veilpost-api admin-create --username <账号> --password-stdin`
；不要把密码写进命令行、环境变量或仓库文件。该命令仅能由有权访问数据目录和数据库密码的本机用户执行，不存在公开注册接口。

本地恢复命令同样只接受标准输入密码，并撤销该账号的全部会话：

- `veilpost-api admin-reset-password --username <账号> --password-stdin`：替换忘记的密码。
- `veilpost-api admin-reset-two-factor --username <账号>`：移除丢失的验证器和全部恢复码；账号未启用两步验证时报错。

根目录对应 `make admin-reset-password` 和 `make admin-reset-two-factor`（可加 `USERNAME=`、`GENERATE_PASSWORD=1`），内部调用
`scripts/admin-create.sh` 的 `ADMIN_ACTION=reset-password` / `reset-two-factor`，凭据处理与创建账号相同。

## 持久化与安全边界

- PostgreSQL 数据库保存用户、Argon2id 密码哈希、会话哈希、待绑定信息、恢复码哈希和限流计数，以及节点（名称、状态、Ed25519
  公钥、代理程序版本、最后通信时间）、注册令牌的 SHA-256 哈希和代理程序请求随机数，以及已安装软件（`installed_apps`：目录版本、配置
  JSON、安装与修改时间）。节点私钥只保存在节点上；未安装的软件不保存任何配置。证书部分保存 DNS 服务商凭据、ACME 账户和证书（见下文）。
- 结构版本记录在 `schema_version` 表中（当前为 2；该表拒绝负数版本）。启动时由一个进程在专用连接上取得会话级咨询锁，在一个可重试的可串行化事务中按顺序执行未应用的迁移，因此同时启动的多个进程只会执行每一步一次；遇到更新版本的数据库拒绝启动。时间戳为 UTC 的 `timestamptz`，二进制值为 `bytea`；接口以 UTC、毫秒精度报告时间。
- 后端以一个拥有自身数据库、没有其他权限的角色登录（Compose 栈中为 `veilpost`）。密码只从 `VPN_DATABASE_PASSWORD_FILE` 指定的文件读取；设置 `VPN_DATABASE_PASSWORD` 或 `VPN_DATABASE_URL` 会使服务拒绝启动，而不会被采用。连接使用 `sslmode=disable`，因为它只经过栈的内部网络。连接错误和日志只给出数据库地址，从不包含角色、密码或连接字符串。启动时后端最多等待数据库两分钟（本地命令 15 秒）。
- 涉及多条语句的写操作都在 `SERIALIZABLE` 事务中执行；因序列化失败或死锁（`40001`、`40P01`）失败的事务会重新执行，间隔随机且逐次增长，最多共执行 8 次，之后报错。此类事务内只做数据库操作，从不调用 ACME、DNS 服务商、Docker 或节点。配合唯一约束和单语句 upsert，并发请求下初始化令牌与注册令牌仍只能使用一次、随机数不能重复、占用检查（`CREDENTIAL_IN_USE`、`CERTIFICATE_IN_USE`）与限流保持准确。
- `master.key` 是首次初始化时随机生成的 32 字节密钥，权限为 0600。它仍是 `VPN_DATA_DIR` 中独立于数据库的文件，因此仅凭数据库导出无法解密加密保存的机密。数据目录不存在时，后端以 0700 权限创建它，从不修改已有的数据目录；只在空目录中创建密钥，因此对含有其他文件却没有密钥的目录（例如旧的 `auth.sqlite`）会拒绝启动。旧 `auth.sqlite` 中的数据不会迁移：若旁边有 `master.key`，后端会使用空的 PostgreSQL 数据库启动并忽略该文件。TOTP 密钥和软件的敏感配置项使用 AES-GCM 加密保存；其他包通过
  `auth` 的 `Seal` / `Unseal` 使用该密钥，附加数据绑定用途（软件配置为 `apps:<id>:<配置项>`
  ），密文不能挪到其他记录或字段。数据库已有结构而密钥缺失时拒绝启动，不能自动重置密钥。数据库记录 `master.key` 的 SHA-256 指纹（`master_key` 表，自结构版本 2 起）；启动时若密钥与之不符，服务报错并拒绝启动，中断的恢复留下的 `master.key.previous` 只有在与指纹相符时才会被放回。
- Cookie 会话令牌为随机 256 位值，数据库只存 SHA-256；完整会话有效期八小时，待验证与绑定流程五分钟。
- 密码登录和完成验证都会轮换令牌；启用 / 关闭两步验证和修改密码会撤销其他会话。用户也可在账号安全页退出其他会话。
- TOTP 采用 SHA-1、六位、30 秒，允许相邻一个时间窗口，同一时间步不能重复使用；恢复码在事务内一次性消费，只在启用成功时返回明文。
- 登录按客户端地址、账号与地址组合、账号三级限流；动态码和恢复码验证按挑战和账号限流；安全设置按会话限流。计数持久化，进程重启不会清零。客户端地址只采信
  `VPN_TRUSTED_PROXIES` 所列代理转发的 `X-Forwarded-For`，未配置时使用 TCP 对端地址；部署在反向代理后面时必须配置，否则所有请求共享代理地址的额度。
- 节点注册令牌随机 256 位、15 分钟有效、只能使用一次，只在创建响应中返回明文。代理程序请求使用 Ed25519 签名（节点
  ID、时间戳、随机数、方法、路径和请求体哈希），时间偏差超过 60 秒拒绝，随机数在有效期内去重；吊销后签名立即失效。`/api/agent/*`
  按节点限流（每 5 分钟 120 次），注册按客户端地址限流（每 5 分钟 30 次），与登录额度互不影响。
- 软件目录用 `embed` 打包在二进制中（`internal/apps/catalog/*.json`），启动时严格校验，清单无效则拒绝启动；不支持远程软件源。已发布镜像按多架构索引摘要固定，AmneziaWG
  指向本仓库 `docker/node/amneziawg` 的本地构建。
- `/api/apps/*` 沿用会话认证和写请求规则；配置按清单严格校验（未知字段、越界值拒绝），敏感项只写不读，任何接口都不返回明文。卸载需要重新输入当前密码，与账号安全操作共用按会话的限流，并删除全部配置；已部署到节点时返回
  `409 APP_DEPLOYED`（节点第 2 阶段之前不会出现）。
- `/api/nodes/*` 沿用会话认证和写请求规则；创建、吊销、为未注册节点重新签发令牌以及删除已吊销节点都需要重新输入当前密码，与账号安全操作共用按会话的限流。
- 过期会话、待绑定状态、限流计数、注册令牌和代理程序随机数在启动时及之后每小时清理一次。
- Web 备份（`POST /api/backups`，需要完整会话并遵守写请求规则）要求已启用两步验证，并提供当前密码和验证器动态码（该时间步会被消耗），与账号安全操作共用按会话的限流；未启用两步验证时返回 `409 TWO_FACTOR_REQUIRED`。后端在一个 `SERIALIZABLE READ ONLY DEFERRABLE` 快照中用 `COPY … TO STDOUT` 导出除五张表之外的全部表（临时表 `sessions`、`setups`、`setup_tokens`、`attempts`，以及记录密钥指纹的 `master_key`，恢复时由恢复过程自行写入），与 `master.key` 和清单（格式版本、应用版本、结构版本、创建时间、各表及其列、行数与 SHA-256、被排除的表）一起打包为 tar 归档，再用 age 口令（scrypt，工作因子 18）整体加密；口令遵循密码规则。文件在内存中生成，以附件形式发送并带 `Cache-Control: no-store`，从不保存在服务器上；创建时超过 64 MiB 的备份会被拒绝。同一时间只运行一个备份或恢复。
- 备份只能在没有数据的控制台上、通过首次初始化恢复：`POST /api/auth/setup/restore` 接受 `multipart/form-data`，依次包含 `token`、`passphrase`、`backup` 三部分。请求到达时即计入初始化限流；初始化令牌通过校验之前，请求在 10 秒内最多可发送 16 KiB，之后才获得上传额度（文件密文 64 MiB 加 64 KiB，整个请求再多 64 KiB）和 5 分钟时间。同一时间只运行一个备份或恢复，从上传开始一直持续到恢复结束。上传内容只在内存中解密和校验，从不写入磁盘：读到 age 流的末尾、工作因子不超过 18、按清单核对归档（每个字段都必须存在、只接受普通条目、所有条目共用一个大小额度、tar 结尾块），以及每张表 COPY 文本的格式（行数与字段数、不含流内结束标记）；结束分隔符之后只允许很短的尾随内容。清单必须排除四张临时表，只能排除本构建排除的表，并且只能导入本构建在该备份结构版本下导出的表。随后在一个持有迁移锁和全部表排他锁的可序列化事务中执行恢复，该事务调低了数据库的错误日志级别，使被拒绝的行不会进入服务器日志（数据库角色被授予 `log_min_messages` 与 `log_min_error_statement` 的 `SET` 权限）：再次确认控制台没有数据，消耗令牌，要求数据库中的对象与本构建的结构完全一致，不带 `CASCADE` 一并删除各表，按备份的结构版本重建结构，检查表清单、列和外键顺序，载入各表，迁移到当前版本（结构版本更新的备份以 `BACKUP_TOO_NEW` 拒绝），要求至少有一个账号，按签发时的规则校验恢复的证书记录，确认备份中的密钥能打开每个加密值，并记录该密钥的 SHA-256 指纹。提交前，后端把当前密钥保留为 `master.key.previous`，并把恢复的密钥写为 `master.key`，每一步都经过已同步的临时文件、重命名和目录同步；它在提交前后持锁切换内存中的密钥，因此无需重启即可继续运行。提交失败时写回原来的密钥；提交结果不明确时，后端在新连接上读取记录的指纹判断，若仍无法判断，则在重启确定密钥之前拒绝加密操作和就绪检查。恢复后会话、待绑定状态、初始化令牌和限流计数均为空，管理员用原来的密码和验证器动态码登录。访问地址、绑定的域名、数据库密码和代理的内部 CA 不在备份中。
- `dns_credentials` 的全部字段作为一个 JSON 整体、`acme_accounts` 的账户私钥与临时 EAB、`certificates` 的证书私钥都用
  `master.key` 以 AES-256-GCM 加密（`auth.Service.Seal`），附加数据绑定用途与记录
  ID，密文不能挪用到其他记录。接口只返回凭据各字段“是否已设置”和修改时间，从不返回凭据、账户私钥或证书私钥；证书链（公开信息）以明文保存，可通过接口下载。EAB
  在 ACME 账户注册成功后删除。
- `/api/dns-credentials/*` 与 `/api/certificates/*` 沿用会话认证和写请求规则；新增、修改、删除凭据需要重新输入当前密码，被证书引用的凭据不能删除。验证凭据按会话限流（5
  分钟 10 次），申请与重新签发证书按会话限流（10 分钟 20 次）。
- 证书签发与续期由 `internal/certs` 的独立调度器在后台执行（最多 2
  个并发），不与每小时的认证清理循环合并：它需要可取消的任务、在申请后立即排队，并在关闭时等待任务退出。启动时与之后每小时检查到期与续期：到期前
  30 天续期（有效期不足 90 天的证书在剩余三分之一时），失败按 1、2、4、8、16、24 小时退避；首次签发失败不自动重试。优雅关闭或删除证书会取消进行中的任务（ACME
  请求绑定任务上下文），中断的任务不记录错误，下次启动时继续，关闭最多等待 `VPN_SHUTDOWN_TIMEOUT`。
- 签发错误只保存错误类别、时间，以及 ACME 问题文档的类型与简短说明（最多 300 字符）；DNS 服务商返回的错误文本从不保存或记录。lego
  的日志被丢弃，后台任务的日志只包含错误类别，不含域名、凭据或令牌。
- 浏览器写请求要求 JSON、同源 Origin 和 `X-Requested-With: Veilpost`；不启用凭据 CORS。代理程序接口不使用 Cookie，以签名认证。所有
  API 响应 `Cache-Control: no-store`。
- Cookie 始终使用 HttpOnly、SameSite=Strict、Path=/；生产模式额外强制 Secure，并要求 HTTPS Origin。
- 日志只记录路由模板、方法、状态和耗时，不记录密码、绑定密钥、恢复码、注册令牌、节点 ID、软件标识、配置值、公钥、签名、Cookie、请求体或查询参数。
- 代理程序长轮询最长保持 25 秒，该路由单独延长写超时；反向代理的读取超时需大于 25 秒。优雅关闭时等待中的长轮询会立即返回。

### 外部网络访问

认证与节点功能不主动访问外部网络。证书功能会由后端发起出站 HTTPS 与 DNS 请求：ACME 目录（默认
`acme-v02.api.letsencrypt.org`，测试环境 `acme-staging-v02.api.letsencrypt.org`，或管理员填写的自定义 `https://`
目录，后端会访问该地址，部署时可在出口防火墙限制）；所选 DNS 服务商的 API（`api.cloudflare.com`、阿里云
`alidns.cn-hangzhou.aliyuncs.com`、`dnspod.tencentcloudapi.com`、`route53.amazonaws.com`）；以及系统解析器（
`/etc/resolv.conf`）和各域名的权威 DNS 服务器，用于检查验证记录是否生效（等待最长 5 分钟）。ACME 请求遵循 `HTTPS_PROXY`
等代理环境变量。服务商客户端只使用界面保存的凭据，不读取主机上的 AWS、阿里云或腾讯云环境变量、配置文件或实例角色。没有证书和凭据时不会发起任何出站请求。

当前按单实例控制台设计；不要让多个后端连接同一数据库横向扩容。请在控制台中创建备份（见上文）。在控制台之外制作的副本必须同时保存数据库和 `master.key`：停止栈后，备份数据库数据卷、后端数据卷和数据库密码。数据库与密钥同时泄漏，或备份文件与其口令同时泄漏，都不在数据库加密的保护范围内。

## 配置

程序读取进程环境变量，`.env.example` 不会自动加载。

| 变量                         | 默认值           | 含义                                                        |
| ---------------------------- | ---------------- | ----------------------------------------------------------- |
| `VPN_ENV`                    | `production`     | `development` 才允许本机 HTTP Cookie                        |
| `VPN_DATA_DIR`               | `data`           | `master.key` 所在目录；Compose 使用 `/data` 命名卷          |
| `VPN_DATABASE_HOST`          | `127.0.0.1`      | PostgreSQL 主机名或 IP；Compose 栈中为 `database`           |
| `VPN_DATABASE_PORT`          | `5432`           | PostgreSQL 端口                                             |
| `VPN_DATABASE_NAME`          | `veilpost`       | 数据库                                                      |
| `VPN_DATABASE_USER`          | `veilpost`       | 角色                                                        |
| `VPN_DATABASE_PASSWORD_FILE` | 空               | 首行为该角色密码的文件；必填                                |
| `VPN_HTTP_ADDR`              | `127.0.0.1:8080` | 监听地址，端口 0 由系统分配                                 |
| `VPN_ACCESS_IP`              | 空               | 控制台 IP；与 `VPN_ACCESS_PORT` 一起决定 API 唯一响应的地址 |
| `VPN_ACCESS_PORT`            | 空               | 控制台端口，设置 `VPN_ACCESS_IP` 时必填                     |
| `VPN_ACCESS_DOMAIN`          | 空               | 绑定的域名；取代 IP，成为 API 唯一响应的地址                |
| `VPN_PROXY_ADMIN`            | 空               | 受管 Caddy 代理的管理 API，`http://host:port`               |
| `VPN_TRUSTED_PROXIES`        | 空               | 逗号分隔的反向代理 IP 或 CIDR，用于识别客户端               |
| `VPN_LOG_LEVEL`              | `info`           | slog 级别                                                   |
| `VPN_SHUTDOWN_TIMEOUT`       | `10s`            | 优雅关闭期限                                                |

已停用的 `VPN_PUBLIC_ORIGIN` 一经设置，服务即拒绝启动；请改用 `VPN_ACCESS_IP` 与 `VPN_ACCESS_PORT`。在回环地址上或 `VPN_ENV=development` 时，接受的 Origin 为 `http://IP:PORT`，否则为 `https://IP:PORT`（省略协议的默认端口）。`Host` 不是该地址的请求返回 `421 MISDIRECTED_REQUEST`，`/api/health` 和 `/api/ready` 除外。生产模式只接受来自回环地址 Origin 的明文 HTTP 写请求。

设置 `VPN_ACCESS_DOMAIN`（一个小写 DNS 名称，Unicode 转为 Punycode，即 `veilpost-api access check-domain` 打印的形式）后，接受的 `Host` 只有该域名，接受的 Origin 只有 `https://DOMAIN`；通过 IP 的请求返回 `421`。它要求 `VPN_ENV=production`、`VPN_ACCESS_IP` 和 `VPN_ACCESS_PORT=443`，否则后端拒绝启动。生产栈通过 `veilpost bind-domain` 设置它。[域名绑定](../../docs/install.zh-CN.md#域名绑定)

`veilpost-api access check-domain [--json] DOMAIN` 报告是否有代理会使用的证书覆盖该域名：状态为 `valid`、已保存的证书链和与之匹配的私钥、处于有效期内、且叶证书覆盖该名称的证书申请（通配符覆盖一级标签）。有多张时，最晚到期的胜出，其次是最近更新的，再次是 ID 最小的。有证书覆盖时退出码为 0，否则为 1；`--json` 输出带规范域名的 `{"domain","covered"}`，有证书覆盖该域名时还包含 `certificateId` 和 `notAfter`。绑定域名期间，删除为其提供服务的证书会返回 `409 CERTIFICATE_IN_USE`，除非另有有效证书覆盖该域名；已过期和签发失败的证书始终可以删除。

原生开发启动器使用 `--listen-file /绝对路径/listen.json` 获取真实 IP、端口及 PID；Compose 使用服务名与固定内部端口，宿主机映射端口仍动态分配。

### 受管代理

设置 `VPN_PROXY_ADMIN`（需同时设置访问地址）后，后端负责生产栈中 Caddy 代理的配置（`internal/proxy`）。启动时通过管理 API 加载完整配置，之后每 10 秒（首次加载成功前每秒）把 Caddy 正在运行的配置与之比较，不一致时重新加载，例如 Caddy 重启后只剩引导配置时。该配置：

- 在容器端口 8443 上只为访问 IP 提供控制台，对其他主机名返回 `421`；后端会再次检查 `Host` 和 `Origin`；
- 回环 IP 使用明文 HTTP；其他 IP 使用 HTTPS，证书由 Caddy 内部 CA 为该 IP 签发，根证书留在代理的数据卷中，不会安装到任何信任库；
- 绑定域名时，只为该域名提供 HTTPS（HTTP/1.1 与 HTTP/2），使用证书模块的证书，发送 `Strict-Transport-Security: max-age=31536000`，且只接受该域名 SNI 的 TLS 连接，因此通过 IP 的连接会在握手时失败。每次比较前都会读取证书链和私钥，因此续期、删除或过期会在 10 秒内生效（续期或删除后立即生效）；私钥只经管理 API 到达 Caddy 并保存在其内存中。数据库无法读取时，已加载的证书只保留到其过期为止。没有有效证书时代理拒绝所有 TLS 连接，后端对此记录一次。管理 API 的重定向从不跟随；
- 把 `/api/*` 连同浏览器的 `Host` 代理到 `backend:8080`，并从镜像提供前端：带 History fallback、`/static/` 文件不可变缓存和安全响应头（`Content-Security-Policy`、`X-Frame-Options: DENY`、`X-Content-Type-Options`、`Referrer-Policy: no-referrer`、跨源与权限策略；不发送 `Server` 头）；
- 让管理 API 只监听内部地址并检查 Host 与 Origin，并关闭配置持久化，不向代理的数据卷写入配置。

错误按不同问题各记录一次，只含状态码，从不包含配置内容。在生产栈中，后端只在内部网络上监听，`VPN_TRUSTED_PROXIES` 指向代理的固定地址。[安装与运维 Veilpost](../../docs/install.zh-CN.md)

## 接口与验证

`GET /api/health` 是存活检查，数据库两秒内未应答时 `GET /api/ready`
返回 `503`；健康检查不代表已创建管理员或已有 VPN 节点。`veilpost-api healthcheck` 按 `VPN_HTTP_ADDR` 的端口访问
`/api/ready`，监听全部地址时使用 `127.0.0.1`。

```bash
make check  # 格式、go vet、真实 PostgreSQL/HTTP/TOTP 测试及竞态检测、构建
make build
./bin/veilpost-api --version
```

测试不与源码放在一起，位于 `tests/<包名>/`，以外部包 `<包名>_test` 的形式只调用公开接口；测试需要的时钟、协作对象注入点与纯函数在各包的 `export.go` 中显式导出。`make test` 和 `make check` 通过 `../../scripts/test-database.py` 运行测试，它会启动一个一次性 PostgreSQL 容器（需要 Docker）；每个测试在其中创建并删除自己的数据库，单独运行 `go test` 会失败并提示该包装脚本。测试覆盖会话持久化、过期与撤销、真实 TOTP、防重放、并发恢复码消费、密码错误、限流、Cookie 与 Origin
校验、日志边界和优雅关闭；节点部分覆盖签名已知向量、重放、时钟偏差、篡改、吊销与长轮询唤醒、注册令牌一次性核销、过期与重新签发、已吊销节点删除、按节点限流和清理；并发测试在 PostgreSQL 上发起相互竞争的请求：用同一个令牌和用多个令牌同时初始化、用同一个注册令牌注册、把同一把密钥同时注册到两个节点、重复的随机数、限流、同时使用同一个动态码和恢复码、删除凭据的同时用它申请证书，以及同时删除绑定域名的两张证书；另有测试强制制造序列化冲突，检查重试及其上限。结构测试覆盖并发首次启动、更新版本的结构、缺失 `master.key`，以及只读的数据目录；备份测试检查结构中的每张表要么被导出、要么被明确排除，且导出的表按外键顺序排列；它们把每张导出表都有数据的备份恢复到新控制台，逐表比较，并比较磁盘和内存中的密钥、用原密码和验证器动态码登录，还覆盖错误口令、被修改和被截断的文件、打不开加密值的密钥、更新的结构（拒绝）与更旧的结构（向前迁移）、已有数据的控制台（拒绝）、恢复前的会话和初始化令牌、并发的恢复与初始化、归档布局、大小与 scrypt 上限，以及 HTTP 接口；软件商店部分覆盖目录清单加载与校验、安装 / 卸载 /
配置接口与权限、配置校验、敏感项加密且不回显，以及日志边界；证书部分覆盖凭据加密与不回显、密文与记录绑定、密码确认、删除限制、域名 /
ACME 目录 / 邮箱 / EAB 校验、退避与续期时间，并用进程内的 Let's Encrypt Pebble 测试 CA 与进程内 DNS
服务器完成真实的签发、续期（新私钥、复用账户）、EAB 注册、错误分类和后台任务取消，不访问公网，不调用真实服务商。证书测试还覆盖为绑定域名选择证书以及拒绝删除该证书。代理测试检查为回环地址、网络地址和绑定域名生成的 Caddy 配置（只接受该域名 SNI 的 TLS、HSTS、无有效证书时不加载证书），并对进程内模拟的管理 API 进行同步（启动时加载、重启后的配置偏离、证书变化、重试与错误报告）。`tests/stack/seedcert` 不是测试：`scripts/production-smoke.py` 构建它，用于在一次性栈中保存由临时 CA 签发的证书；任何构建、镜像或发布都不包含它。测试数据库只存在于本次运行的一次性容器中，数据目录使用临时目录；它们从不接触开发数据卷。

ACME 客户端为 `github.com/go-acme/lego/v4`，只导入 Cloudflare、阿里云 DNS、腾讯云 DNSPod 与 AWS Route 53 四个 DNS
子包；Pebble（`github.com/letsencrypt/pebble/v2`）只用于测试，不进入构建产物。备份使用 age 的参考实现 `filippo.io/age` 加密。Go 模块路径为
`github.com/wheakerd/veilpost/app/backend`；版本与依赖由 `.go-version`、`go.mod`、`go.sum` 管理。Makefile
优先使用仓库 `.runtime/toolchains/` 中的 Go，也支持 `GO=/path/to/go`。构建和模块缓存位于仓库 `.runtime/`，不进入 Git。
