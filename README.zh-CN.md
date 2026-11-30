<div align="center">

# <img src="docs/assets/veilpost-icon.svg" width="32" height="32" alt=""> **Veilpost**

**自托管的多协议 VPN 节点控制台。**

[English](README.md) | 简体中文

[![CI 构建状态](https://github.com/wheakerd/veilpost/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/wheakerd/veilpost/actions/workflows/ci.yml)
[![发布版本](https://img.shields.io/badge/Releases-4b4ee6?logo=github)](https://github.com/wheakerd/veilpost/releases)
[![议题](https://img.shields.io/badge/Issues-41485b?logo=github)](https://github.com/wheakerd/veilpost/issues)
[![拉取请求](https://img.shields.io/badge/Pull%20requests-41485b?logo=github)](https://github.com/wheakerd/veilpost/pulls)

[快速开始](#快速开始) ·
[使用控制台](#使用控制台) ·
[运行与维护开发环境](#运行与维护开发环境) ·
[开发与打包](#开发与打包) ·
[文档索引](#文档索引)

![Veilpost 宣传卡片，右侧为线框地球](docs/assets/veilpost-card.zh-CN.png)

</div>

## 快速开始

要在 Linux 服务器上运行 Veilpost，下载某个版本的安装脚本并以 root 身份运行。它会按需安装 Docker、启动控制台，并打印创建首个管理员的初始化链接。[安装与运维 Veilpost](docs/install.zh-CN.md)

```bash
curl -fLO https://github.com/wheakerd/veilpost/releases/download/v0.1.0/veilpost-v0.1.0-install.sh
sudo sh veilpost-v0.1.0-install.sh
```

使用 Compose 进行本地开发时，准备 Git、Docker（含 Compose 插件）、GNU Make 和 Python 3.11 或更高版本。

```bash
git clone https://github.com/wheakerd/veilpost.git
cd veilpost
make start
```

`make start` 构建前后端并等待服务就绪。首次启动时会询问控制台 IP 地址，直接回车即使用 `127.0.0.1`。尚无管理员时，它会打印一次性初始化链接并在浏览器中打开。在该页面创建管理员后即登录到默认地址 <http://127.0.0.1:3000>。链接 15 分钟后过期，`make start` 会持续打印新链接，直到管理员创建成功，然后打印后续步骤。

如需改在终端中创建管理员，运行 `make admin-create`。需要随机密码时，运行 `make admin-create GENERATE_PASSWORD=1 USERNAME=admin`；命令会显示凭据文件的位置，默认保存在 `.runtime/admin-credentials/` 下。将密码存入密码管理器后删除该文件。

## 使用控制台

### 接入 VPN 节点

从节点可访问的地址打开控制台，接入远程节点时使用 HTTPS。在 **VPN 节点** 中创建节点，再到节点主机运行界面给出的注册命令。按提示输入一次性令牌，然后运行 `veilpost-agent run`。节点列表会显示在线状态、最后通信时间和代理程序版本。

在线节点启用安装后，点击 **安装 Docker**，选择软件源并跟踪安装状态。[准备节点的软件源](app/agent/README.zh-CN.md#在节点宿主机安装-docker-engine)

### 配置 VPN 软件

在 **软件商店** 的内置目录中启用 Xray-core、Hysteria 2 或 AmneziaWG，再打开对应的软件页面，在控制台编辑并保存设置。

### 申请 TLS 证书

在 **DNS 服务商** 中添加可以管理目标域名解析记录的凭据。支持 Cloudflare、阿里云 DNS、腾讯云 DNSPod 和 AWS Route 53。

在 **证书** 中填写域名，选择凭据并提交申请。Veilpost 使用 ACME DNS-01 验证域名，并自动续期证书。默认使用 Let's Encrypt，也支持自定义 ACME 目录。

在生产安装中，证书还可以让控制台使用自己的域名：`veilpost bind-domain DOMAIN` 把控制台切换到 443 端口上的 `https://DOMAIN` 并关闭 IP 访问，`veilpost unbind-domain` 恢复 IP 访问。[域名绑定](docs/install.zh-CN.md#域名绑定)

### 设置账号和界面

在 **账号安全** 中启用 TOTP 两步验证并保存恢复码。在 **偏好设置** 中选择主题、视觉模式或界面语言。界面默认跟随浏览器语言，支持简体中文、English、繁體中文和 Русский。

### 备份与恢复控制台

启用两步验证后，在 **账号安全** › **备份** 中可以下载一个包含控制台数据和 `master.key` 的加密文件；需要输入密码、验证器动态码，以及为这份备份设置的口令。恢复时，安装一个新的控制台，在其初始化页面选择 **改为从备份恢复**；之后备份中的账号用原来的密码和验证器登录。备份永远不会覆盖正在使用的控制台。[备份](docs/install.zh-CN.md#备份)

## 运行与维护开发环境

| 操作                       | 命令               |
| -------------------------- | ------------------ |
| 查看服务状态和实际访问地址 | `make status`      |
| 查看前后端日志             | `make logs`        |
| 修改后端后重新构建并启动   | `make restart`     |
| 停止开发环境               | `make stop`        |
| 重新打印初始化链接         | `make setup-token` |

前端修改通过热更新生效。运行 `FRONTEND_PORT=0 make start` 可选用一个空闲的宿主机端口。需要手动打开浏览器时，用 `OPEN_BROWSER=false make start` 启动；`SETUP_WAIT=false make start` 不等待初始化即返回。首次启动时选择的控制台 IP 保存在 `.runtime/dev-access.env` 中，`VPN_ACCESS_IP=<地址> make start` 可修改它。控制台只响应该地址和端口。开发环境使用明文 HTTP，因此只应在可信网络中使用非回环地址。

Compose 把控制台数据保存在 PostgreSQL 的 `database-data` 卷中；后端从 `auth-data` 卷读取 `master.key`。数据库密码位于 `.runtime/compose/veilpost-dev/`。先停止服务，再一并备份两个卷和该目录。

### 恢复管理员登录

- 忘记密码时，运行 `make admin-reset-password USERNAME=admin`。
- 验证器和恢复码均遗失时，运行 `make admin-reset-two-factor USERNAME=admin` 关闭两步验证。

将 `admin` 替换为要恢复的账号名。两种操作都会撤销该账号的现有会话。

## 开发与打包

本地检查需要仓库指定版本的 Go、Node、Bun、C 编译器，以及为测试运行一次性 PostgreSQL 的 Docker。安装依赖和 Playwright Chromium 后运行检查。

```bash
make install
(cd app/frontend && bunx playwright install chromium)
make check
```

要用已安装的 Chrome 运行浏览器测试，可执行 `PLAYWRIGHT_CHANNEL=chrome make check`。

安装依赖后，可用 `make native-start` 和 `make native-stop` 启停原生调试环境。原生模式使用独立的数据目录，并运行自己的 PostgreSQL 容器 `veilpost-native-database`。切换模式前先停止当前环境，释放前端默认端口 3000。

运行 `make build` 生成前端静态文件以及 `veilpost-api` 和 `veilpost-agent` 二进制文件。`make release VERSION=v0.1.0` 为 Linux `amd64` 和 `arm64` 构建后端与代理镜像、安装脚本与部署包，以及节点代理归档，连同校验和输出到 `dist/releases/v0.1.0/` 和 `dist/images/v0.1.0/`。推送版本标签会触发 GitHub Actions 发布工作流：运行 CI，把镜像发布到 GitHub Container Registry，然后发布版本。

## 文档索引

| 主题                         | 指南                                                                                                                         |
| ---------------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| 控制台、API 服务端与节点代理 | [前端](app/frontend/README.zh-CN.md) · [后端配置与数据](app/backend/README.zh-CN.md) · [代理使用](app/agent/README.zh-CN.md) |
| 生产安装与运维               | [安装与运维 Veilpost](docs/install.zh-CN.md)                                                                                 |
| 工具链、部署包与 CI          | [开发与发布](docs/releasing.zh-CN.md)                                                                                        |
| VPN 部署参考                 | [软路由配置](docker/soft-router/README.zh-CN.md) · [AmneziaWG 节点镜像](docker/node/amneziawg/README.zh-CN.md)               |
