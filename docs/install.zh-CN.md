# 安装与运维 Veilpost

[English](install.md) | 简体中文

Veilpost 以 Docker Compose 栈的形式运行在 Linux 主机上，包含三个容器：`backend`（`veilpost-api` 服务）、`database`（PostgreSQL 18，保存控制台数据）和 `proxy`（Caddy 与控制台静态文件）。只有代理发布端口；后端通过内部网络上的 Caddy 管理 API 配置代理。数据库不发布端口，只与后端共享另一个内部网络。所有容器都不挂载 Docker 套接字。

## 安装

每个版本都提供 `veilpost-VERSION-install.sh`。下载所需版本的安装脚本，并以 root 身份运行：

```bash
curl -fLO https://github.com/wheakerd/veilpost/releases/download/v0.1.0/veilpost-v0.1.0-install.sh
sudo sh veilpost-v0.1.0-install.sh
```

安装脚本会：

1. 只安装缺失的软件：带 Compose 插件的 Docker Engine、`curl`、`openssl` 和 `tar`。它读取 `/etc/os-release`，使用发行版软件包（Ubuntu、Fedora、Alpine、Arch、openSUSE）或 Docker 官方软件源（Debian、RHEL、CentOS Stream、Rocky Linux、AlmaLinux）。它从不升级整个系统；在其他发行版上，或没有 root 与 `sudo` 时，会报错退出。
2. 下载其版本的部署包（`veilpost-VERSION-deploy.tar.gz`），使用前校验其 SHA-256。
3. 创建安装目录（默认 `/opt/veilpost`），询问控制台 IP 地址（默认 `127.0.0.1`）和端口（默认：从 10000–32767 中随机选取的空闲端口），以 `0600` 权限写入 `/opt/veilpost/.env`，并一同写入数据库网络（`VPN_DATABASE_SUBNET`，默认 `10.250.250.240/29`；可在运行安装脚本时通过环境变量指定其他网段）。它在 `/opt/veilpost/secrets/` 中生成两个随机数据库密码，一个用于后端的角色，一个用于数据库超级用户，并把数据库的访问规则写入 `/opt/veilpost/database-hba.conf`。这些密码从不打印。
4. 拉取发布版 `compose.yaml` 按摘要固定的镜像，启动栈，并把 `veilpost` 命令安装到 `/usr/local/bin`。
5. 尚无管理员时，打印一次性初始化链接（15 分钟内有效）并等待；链接过期时打印新链接。打开链接创建管理员，然后在 **账号安全** 中开启两步验证；若要把已有的控制台迁移到这里，请在同一页面恢复它的备份（[备份](#备份)）。

没有终端时，安装脚本使用 `127.0.0.1` 和随机端口。选项 `--dir DIR`、`--ip IP` 和 `--port PORT`（或 `--port random`）可预先回答这些问题；`VPN_SETUP_WAIT=false` 不等待初始化即返回。按 Ctrl+C 停止等待；最后一个链接在过期前仍然有效，`veilpost setup-token` 会打印新链接。

如需在安装过程中不下载文件，可先下载该版本的部署包和 `SHA256SUMS`，校验后解压部署包并运行其中的 `install.sh`：

```bash
sha256sum --ignore-missing --check SHA256SUMS
mkdir veilpost-deploy && tar -xzf veilpost-v0.1.0-deploy.tar.gz -C veilpost-deploy
sudo sh veilpost-deploy/install.sh
```

在已有安装上再次运行安装脚本，会保留其设置和数据，并安装该版本的部署文件。

## 访问地址

控制台只在配置的地址上应答，也只接受发往该地址的请求：

| 控制台 IP           | 地址                    | 证书                   |
| ------------------- | ----------------------- | ---------------------- |
| 回环地址            | `http://127.0.0.1:PORT` | 无                     |
| 其他任意 IP         | `https://IP:PORT`       | 本安装的内部 CA        |
| 任意 IP，已绑定域名 | `https://DOMAIN`        | 在**证书**中签发的证书 |

使用回环地址时，从另一台电脑通过使用相同本地端口的 SSH 隧道访问控制台，因为控制台只接受自己的地址：`ssh -L PORT:127.0.0.1:PORT host`，然后打开 `http://127.0.0.1:PORT`。

使用其他 IP 地址时，代理会在其数据卷中创建私有证书颁发机构，并为该 IP 签发证书。浏览器不认识这个颁发机构，因此会警告一次。继续之前，请用 `veilpost ca-fingerprint` 核对警告中的证书，该命令打印根证书的 SHA-256 指纹。新安装会创建新的颁发机构。

使用 `veilpost set-ip IP` 或 `veilpost set-port PORT`（`random` 选取空闲端口）更改地址。两者都会改写 `.env` 并重建容器。安装脚本和 `set-ip` 接受属于本机的 IPv4 地址。`set-port` 只适用于 IP 访问；已绑定域名时它会拒绝执行。`set-ip` 会保留已绑定的域名，并在域名的 DNS 记录未指向新 IP 时发出警告。

## 域名绑定

绑定域名后，控制台只在控制台 IP 的 443 端口上以 `https://DOMAIN` 应答，使用控制台证书模块签发的证书，并关闭 IP 访问。

1. 通过 IP 地址登录，在 **DNS 服务商**中添加凭据，并在**证书**中为该域名（或覆盖它的通配符域名）签发证书。
2. 将该域名的 DNS 记录指向控制台 IP，或指向把 443 端口转发到它的地址。
3. 在主机上运行 `veilpost bind-domain console.example.com`。它会询问后端是否有有效证书覆盖该域名（`veilpost-api access check-domain`），在域名未解析到控制台 IP 时发出警告，把域名写入 `.env` 并重建栈。主机上的 443 端口必须空闲。

绑定域名期间：

- 代理只在控制台 IP 上发布 443 端口；没有 80 端口监听，也没有从 HTTP 的跳转。响应只为该域名带有 `Strict-Transport-Security: max-age=31536000`，不含 `includeSubDomains` 或 `preload`。
- 通过 IP 或任何其他名称发起的连接会在 TLS 握手时失败；`Host` 不同的请求得到 `421`。后端也会按该域名检查 `Host` 和 `Origin`。
- 后端在启动时、每次续期后，以及代理丢失配置时（例如重启后），通过内部网络把证书加载到代理。私钥从不写入代理的数据卷。
- 有多张证书覆盖该域名时，使用最晚到期的那张。没有其他有效证书覆盖该域名时，正在使用的证书不能删除。
- 如果不再有有效证书覆盖该域名（已删除、已过期，或续期持续失败直到过期），后端会记录错误，代理拒绝所有 TLS 连接；IP 访问仍然关闭。新签发的证书无需重启即可生效。

`veilpost unbind-domain` 移除域名，并在绑定前使用的 IP 和端口上重新提供控制台（该端口被占用时改用空闲端口）。它完全在主机上运行，因此是域名、DNS 或证书出现故障时的恢复方式。

## 管理命令

| 命令                                            | 用途                                              |
| ----------------------------------------------- | ------------------------------------------------- |
| `veilpost status`                               | 容器、控制台地址及其是否应答                      |
| `veilpost logs [-f] [backend\|proxy\|database]` | 最近的日志                                        |
| `veilpost start` / `stop` / `restart`           | 启动、停止或重启栈                                |
| `veilpost setup-token`                          | 打印初始化链接，直到首个管理员创建                |
| `veilpost admin-create [USERNAME]`              | 在终端中创建管理员                                |
| `veilpost admin-reset-password USERNAME`        | 替换遗忘的密码并撤销该账号的会话                  |
| `veilpost admin-reset-two-factor USERNAME`      | 移除丢失的两步验证并撤销该账号的会话              |
| `veilpost set-ip IP`                            | 在本机的另一个 IP 地址上提供控制台                |
| `veilpost set-port PORT\|random`                | 在另一个端口上提供控制台（仅限 IP 访问）          |
| `veilpost bind-domain DOMAIN`                   | 只在 443 端口以 `https://DOMAIN` 提供控制台       |
| `veilpost unbind-domain`                        | 移除域名并恢复 IP 访问                            |
| `veilpost ca-fingerprint`                       | 内部 CA 的指纹（仅限非回环 IP；绑定域名时不适用） |
| `veilpost upgrade VERSION`                      | 安装另一个版本的部署文件和镜像                    |
| `veilpost version`                              | 已安装的版本                                      |

管理员命令从终端无回显读取密码，或从标准输入读取一行；密码从不出现在参数或环境变量中。用户名为 3–64 位 ASCII 字母、数字、点、下划线或连字符；密码至少 12 个字符。后端操作以 `veilpost-api` 命令在后端容器内运行。

`veilpost upgrade v0.2.0` 下载该版本的部署包，按该版本的 `SHA256SUMS` 校验，替换 `compose.yaml`、`database-init.sh` 和 `veilpost` 脚本，拉取固定的镜像并重建栈。`.env`、数据库密码和数据卷保持不变。如果某个版本改用另一个 PostgreSQL 主版本，需要导出并恢复数据库，`upgrade` 不会执行这一步。

安装脚本、`veilpost start` 和 `veilpost upgrade` 在使用数据库密码之前会检查 `secrets/`，`veilpost status` 也会检查它：它必须是目录而非符号链接、属于安装目录的所有者、权限为 `0700`。若目录属于当前用户，则直接修正权限，否则停止。`status` 只检查该目录，不检查密码文件。若数据库数据卷已存在而某个密码文件缺失，安装脚本、`start` 和 `upgrade` 会在做出任何更改之前停止，并提示从备份恢复 `secrets/`，因为新密码会使后端无法登录现有数据库。密码只写入一次，经由 `secrets/` 中的临时文件写入，从不覆盖已有文件。

## 备份

在控制台的 **账号安全** › **备份** 中创建备份（个人中心中也可以）。需要已启用两步验证，并输入当前密码、验证器动态码，以及两次输入长度为 12 个字符至 256 字节的备份口令。浏览器会下载一个加密文件 `veilpost-backup-YYYYMMDDTHHMMSSZ.age`；服务器上不保留任何副本。文件包含全部账号、设置、节点记录、已安装的软件、DNS 服务商凭据、ACME 账户和证书，以及 `master.key`，因此同时持有文件和口令的人可以读取控制台的所有机密。请把口令与文件分开保存：没有口令就无法恢复备份。

备份不包含访问地址、绑定的域名、数据库密码和代理的内部 CA，也不保存会话、未完成的两步验证绑定、初始化令牌和限流计数。

恢复时，先安装一个新的控制台（在另一台主机上，或在删除旧安装之后的同一台主机上），打开安装脚本或 `veilpost setup-token` 打印的初始化链接，选择 **改为从备份恢复**，选择备份文件并输入口令。备份只会恢复到既没有管理员也没有数据的控制台；正在使用的控制台永远不会被覆盖。控制台无需重启即切换到备份中的数据和密钥；之后用备份中的账号、密码和验证器登录。由更新版本的 Veilpost 创建的备份会被拒绝，请先升级新安装；更旧版本的备份会迁移到当前版本。恢复后的控制台使用新安装的访问地址；如需绑定域名，请重新执行 `veilpost bind-domain DOMAIN`。

该文件是用口令加密的标准 [age](https://age-encryption.org) 文件，因此也可以离线用 `age -d` 打开。其中是一个 tar 归档，包含清单、`master.key`，以及每张表一个 PostgreSQL `COPY` 文件。备份最大 64 MiB。暂不支持定时备份。

数据库记录能打开其机密的 `master.key` 的指纹。若后端因“master.key does not match the key recorded in the database”停止，说明 `backend-data` 数据卷中的密钥不属于这些数据：请放回匹配的密钥。恢复中断后，若 `master.key.previous` 与指纹相符，后端会自动放回它；后端绝不会用不匹配的密钥替换现有密钥。

## 文件与数据

| 路径或数据卷           | 内容                                                                                                                                                                                                                                                                                       |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `/opt/veilpost/.env`   | `COMPOSE_PROJECT_NAME`、`VPN_ACCESS_IP`、`VPN_ACCESS_PORT`、`VPN_DATABASE_SUBNET`；权限 `0600`                                                                                                                                                                                             |
|                        | 绑定域名时还有 `VPN_ACCESS_DOMAIN`、`VPN_ACCESS_PORT=443` 和 `VPN_ACCESS_IP_PORT`（`unbind-domain` 恢复的 IP 端口）                                                                                                                                                                        |
| `compose.yaml`         | 栈定义，所有镜像均按摘要固定                                                                                                                                                                                                                                                               |
| `database-init.sh`     | 在 `database-data` 数据卷为空时创建数据库角色和数据库；权限 `0644`                                                                                                                                                                                                                         |
| `secrets/`             | 权限 `0700`；存放 `database-password`（后端角色的密码，由后端读取，数据库只在初始化时设置一次）和 `database-superuser-password`（数据库超级用户的密码，只由数据库读取）。两个文件的权限都是 `0644`，以便容器内的用户通过绑定挂载读取它们，而权限为 `0700` 的目录会阻止主机上的其他用户访问 |
| `database-hba.conf`    | 数据库的访问规则，每次启动前根据 `VPN_DATABASE_SUBNET` 重写，并以只读方式挂载；权限 `0644`，以便数据库的用户读取（其中不含机密）                                                                                                                                                           |
| `veilpost`             | 管理脚本                                                                                                                                                                                                                                                                                   |
| `proxy-ca.crt`         | 内部 CA 根证书的公开副本，`veilpost` 用它检查控制台                                                                                                                                                                                                                                        |
| `database-data` 数据卷 | PostgreSQL 数据库                                                                                                                                                                                                                                                                          |
| `backend-data` 数据卷  | `master.key`，用于加密数据库中保存的机密（恢复中断时还有 `master.key.previous`）                                                                                                                                                                                                           |
| `proxy-data` 数据卷    | 内部 CA 及代理的证书                                                                                                                                                                                                                                                                       |

后端以 `veilpost` 角色登录数据库；该角色拥有 `veilpost` 数据库，没有其他权限。超级用户 `postgres` 无法通过网络登录；恢复时只能在容器内使用，即在 `/opt/veilpost` 中运行 `docker compose exec database psql -U postgres`。超级用户有自己的密码，后端永远看不到它。数据库每次启动时都从只读的 `database-hba.conf` 加载访问规则，因此规则从不依赖数据卷，即使首次初始化中途被打断也是如此。密码、访问规则和 `database-init.sh` 都以只读方式挂载并带有 SELinux 标签，因此栈在强制启用 SELinux 的主机上同样可以运行。

备份在控制台中创建（[备份](#备份)）。如需改为复制文件，请在栈停止时（`veilpost stop`）进行：`database-data` 和 `backend-data` 数据卷以及 `secrets/` 必须一起保存，因为数据库中保存的机密只能用 `master.key` 解密。切勿对安装执行 `docker compose down -v`：它会删除这些数据卷。

容器使用内部网络 `10.250.250.248/29`（代理与后端）和 `10.250.250.240/29`（后端与数据库）。若前者与主机的某个网络冲突，请在 `.env` 中设置 `VPN_CONTROL_SUBNET`、`VPN_PROXY_ADDRESS` 和 `VPN_BACKEND_ADDRESS`（两个地址都须在该网段内），然后在 `/opt/veilpost` 中运行 `docker compose down`（切勿加 `-v`）和 `veilpost start`。数据库只允许后端从 `VPN_DATABASE_SUBNET` 指定的网段登录。若该网段冲突，请在 `.env` 中修改它，在 `/opt/veilpost` 中运行 `docker compose down`（切勿加 `-v`），再运行 `veilpost start`，它会相应地重写 `database-hba.conf`。

后端只为证书发出外部请求（ACME 和 DNS 服务商 API）。[后端配置与数据](../app/backend/README.zh-CN.md)
