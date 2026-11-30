# 安装与运维 Veilpost

[English](install.md) | 简体中文

Veilpost 以 Docker Compose 栈的形式运行在 Linux 主机上，包含两个容器：`backend`（`veilpost-api` 服务及其 SQLite 数据）和 `proxy`（Caddy 与控制台静态文件）。只有代理发布端口；后端通过内部网络上的 Caddy 管理 API 配置代理。两个容器都不挂载 Docker 套接字。

## 安装

每个版本都提供 `veilpost-VERSION-install.sh`。下载所需版本的安装脚本，并以 root 身份运行：

```bash
curl -fLO https://github.com/wheakerd/veilpost/releases/download/v0.1.0/veilpost-v0.1.0-install.sh
sudo sh veilpost-v0.1.0-install.sh
```

安装脚本会：

1. 只安装缺失的软件：带 Compose 插件的 Docker Engine、`curl`、`openssl` 和 `tar`。它读取 `/etc/os-release`，使用发行版软件包（Ubuntu、Fedora、Alpine、Arch、openSUSE）或 Docker 官方软件源（Debian、RHEL、CentOS Stream、Rocky Linux、AlmaLinux）。它从不升级整个系统；在其他发行版上，或没有 root 与 `sudo` 时，会报错退出。
2. 下载其版本的部署包（`veilpost-VERSION-deploy.tar.gz`），使用前校验其 SHA-256。
3. 创建安装目录（默认 `/opt/veilpost`），询问控制台 IP 地址（默认 `127.0.0.1`）和端口（默认：从 10000–32767 中随机选取的空闲端口），并以 `0600` 权限写入 `/opt/veilpost/.env`。
4. 拉取发布版 `compose.yaml` 按摘要固定的镜像，启动栈，并把 `veilpost` 命令安装到 `/usr/local/bin`。
5. 尚无管理员时，打印一次性初始化链接（15 分钟内有效）并等待；链接过期时打印新链接。打开链接创建管理员，然后在 **账号安全** 中开启两步验证。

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

| 命令                                       | 用途                                              |
| ------------------------------------------ | ------------------------------------------------- |
| `veilpost status`                          | 容器、控制台地址及其是否应答                      |
| `veilpost logs [-f] [backend\|proxy]`      | 最近的日志                                        |
| `veilpost start` / `stop` / `restart`      | 启动、停止或重启栈                                |
| `veilpost setup-token`                     | 打印初始化链接，直到首个管理员创建                |
| `veilpost admin-create [USERNAME]`         | 在终端中创建管理员                                |
| `veilpost admin-reset-password USERNAME`   | 替换遗忘的密码并撤销该账号的会话                  |
| `veilpost admin-reset-two-factor USERNAME` | 移除丢失的两步验证并撤销该账号的会话              |
| `veilpost set-ip IP`                       | 在本机的另一个 IP 地址上提供控制台                |
| `veilpost set-port PORT\|random`           | 在另一个端口上提供控制台（仅限 IP 访问）          |
| `veilpost bind-domain DOMAIN`              | 只在 443 端口以 `https://DOMAIN` 提供控制台       |
| `veilpost unbind-domain`                   | 移除域名并恢复 IP 访问                            |
| `veilpost ca-fingerprint`                  | 内部 CA 的指纹（仅限非回环 IP；绑定域名时不适用） |
| `veilpost upgrade VERSION`                 | 安装另一个版本的部署文件和镜像                    |
| `veilpost version`                         | 已安装的版本                                      |

管理员命令从终端无回显读取密码，或从标准输入读取一行；密码从不出现在参数或环境变量中。用户名为 3–64 位 ASCII 字母、数字、点、下划线或连字符；密码至少 12 个字符。后端操作以 `veilpost-api` 命令在后端容器内运行。

`veilpost upgrade v0.2.0` 下载该版本的部署包，按该版本的 `SHA256SUMS` 校验，替换 `compose.yaml` 和 `veilpost` 脚本，拉取固定的镜像并重建栈。`.env` 和数据卷保持不变。

## 文件与数据

| 路径或数据卷          | 内容                                                                                                                |
| --------------------- | ------------------------------------------------------------------------------------------------------------------- |
| `/opt/veilpost/.env`  | `COMPOSE_PROJECT_NAME`、`VPN_ACCESS_IP`、`VPN_ACCESS_PORT`；权限 `0600`                                             |
|                       | 绑定域名时还有 `VPN_ACCESS_DOMAIN`、`VPN_ACCESS_PORT=443` 和 `VPN_ACCESS_IP_PORT`（`unbind-domain` 恢复的 IP 端口） |
| `compose.yaml`        | 栈定义，两个镜像均按摘要固定                                                                                        |
| `veilpost`            | 管理脚本                                                                                                            |
| `proxy-ca.crt`        | 内部 CA 根证书的公开副本，`veilpost` 用它检查控制台                                                                 |
| `backend-data` 数据卷 | SQLite 数据库和 `master.key`                                                                                        |
| `proxy-data` 数据卷   | 内部 CA 及代理的证书                                                                                                |

请在栈停止时（`veilpost stop`）备份 `backend-data` 数据卷；数据库和 `master.key` 必须一起保存。切勿对安装执行 `docker compose down -v`：它会删除两个数据卷。

容器使用内部网络 `10.250.250.248/29`。若它与主机的某个网络冲突，请在 `.env` 中设置 `VPN_CONTROL_SUBNET`、`VPN_PROXY_ADDRESS` 和 `VPN_BACKEND_ADDRESS`（两个地址都须在该网段内），然后在 `/opt/veilpost` 中运行 `docker compose down`（切勿加 `-v`）和 `veilpost start`。

后端只为证书发出外部请求（ACME 和 DNS 服务商 API）。[后端配置与数据](../app/backend/README.zh-CN.md)
