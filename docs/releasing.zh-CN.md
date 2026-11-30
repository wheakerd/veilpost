# 开发命令与版本发布

[English](releasing.md) | 简体中文

仓库根目录的 Makefile 是本地开发和 GitHub Actions 的统一入口。前端继续使用 Node 26.13.1、Bun 1.4.4；后端使用 Go 1.27.4。具体版本分别从 `app/frontend/.nvmrc`、`app/frontend/package.json` 和 `app/backend/.go-version` 读取。

## 开发与检查

`make start` / `stop` / `restart` / `status` / `logs` 管理当前项目的 Docker Compose 服务。Compose 中后端信任私有网段内的前端代理转发的客户端地址（`VPN_TRUSTED_PROXIES`），仅用于开发。前端默认发布在控制台 IP（首次启动时询问，默认 `127.0.0.1`，保存在 `.runtime/dev-access.env` 中，可用 `VPN_ACCESS_IP` 修改）的 3000 端口，后端宿主机端口动态分配；容器间使用服务名 `backend:8080`。后端通过 `VPN_ACCESS_IP` 和 `VPN_ACCESS_PORT` 获得同一地址，只响应发往该地址的请求。`FRONTEND_PORT=0` 可为前端选择一个空闲端口，`OPEN_BROWSER=false` 关闭宿主机浏览器自动打开。

尚无管理员时，`make start` 会打印一次性初始化链接（15 分钟内有效），在浏览器中打开并等待：当前链接过期时打印新链接，在初始化页面创建管理员后打印后续步骤。`make setup-token` 单独执行同样的等待，`SETUP_WAIT=false` 或 `CI` 会跳过等待。链接把令牌放在 URL 片段中，浏览器不会把片段发送给服务器；页面会立即把它从地址栏移除。也可以运行 `make admin-create`：终端内交互式输入账号和密码，非交互环境自动生成随机密码、默认账号 `admin`。显式生成可用 `make admin-create GENERATE_PASSWORD=1 USERNAME=admin`。这条命令直接使用 Shell，不依赖 Python；所有凭据通过标准输入传给后端，不出现在命令行中。真实账号和会话保存在 `auth-data` 命名卷，重建 / 停止容器不删除数据。备份需包含 SQLite 文件和 `master.key`；不要使用 `docker compose down -v` 清除开发数据。

前端源码挂载到容器并支持 HMR；后端修改后运行 `make restart` 重新构建。`docker/soft-router/` 中的 VPN 部署参考配置不参与此编排。

## 生产安装

发布版以 Docker Compose 栈的形式安装，由后端和 Caddy 代理组成，并附带安装脚本和 `veilpost` 管理命令；不再提供在宿主机服务管理器下运行的二进制部署。[安装与运维 Veilpost](install.zh-CN.md)

在各节点宿主机直接运行 `veilpost-agent`。启用 Docker Engine 安装时，登记该节点的签名 APT 软件源。[节点代理配置](../app/agent/README.zh-CN.md)

## 开发用管理员脚本

`make admin-create`、`make admin-reset-password` 和 `make admin-reset-two-factor` 对开发栈运行 `scripts/admin-create.sh`。原生开发时，用 `VPN_API_BIN=/path/veilpost-api VPN_DATA_DIR=/path/data` 指向后端二进制和数据目录。脚本不需要 Python、Node、Go SDK 或 Make；生成的凭据保存在 `.runtime/admin-credentials/`，也可用 `VPN_CREDENTIALS_DIR` 指定可写的私有目录。账号创建不会重置已有密码。生产安装改用 `veilpost admin-create`。

随机密码由系统 [OpenSSL rand](https://docs.openssl.org/master/man1/openssl-rand/) 生成，读取 32 个随机字节，输出 64 位十六进制字符。凭据文件权限为 `600`、目录为 `700`，明文不输出到终端；请保存到密码管理器后删除该文件。

缺少所需命令时读取 `/etc/os-release`（或 `/usr/lib/os-release`），安装 OpenSSL/coreutils 后重新检查并继续：Debian/Ubuntu 使用 apt-get，Fedora/RHEL 系使用 dnf/yum，Alpine 使用 apk，Arch 系使用 pacman，openSUSE/SLES 使用 zypper。只安装缺失工具对应的软件包，不进行全系统升级或更换软件源；Arch 使用已有同步数据库，过期时需要管理员先维护系统。安装使用 root 或 sudo，非交互模式要求 `sudo -n` 可用；不支持的发行版、权限不足、工具仍缺失或安装失败都会明确退出，不会继续创建账号。

## 检查与打包

```bash
make install
PLAYWRIGHT_CHANNEL=chrome make check
make build
make release VERSION=v0.1.0
```

原生检查需要固定版本 Go、Node、Bun、GNU Make、Python 3.11+ 和 C 编译器。浏览器测试默认四个 worker，使用 4173 及随机后端端口；通过真实 Go/SQLite 服务验证，不使用接口 Mock。临时测试账号、数据库和密钥在测试结束后销毁。首次安装浏览器可在 app/frontend 中运行 `bunx playwright install chromium`。`make build` 将前端产物输出到仓库根目录 `dist/frontend/`，并产出 `app/backend/bin/veilpost-api` 与 `app/agent/bin/veilpost-agent`。

在装有 `flock` 的 Linux 上，可使用 `make native-start`、`make native-stop`、`make native-restart`、`make native-status` 和 `make native-logs` 管理原生开发环境。Go 后端控制器持有共享的开发锁，并调用 TypeScript 前端启动器。只管理后端时，可使用 `make -C app/backend dev-start` 和对应的 `dev-stop`、`dev-restart`、`dev-status`、`dev-logs` 目标。原生开发与 Compose 各自使用独立的数据库。切换前先停止当前环境，释放前端端口。

## 发布产物

支持 `vMAJOR.MINOR.PATCH` 和带预发布标识的版本，例如 `v0.1.0-rc.1`；不接受前导零、路径、空白或构建元数据 `+...`。

`make release` 需要带 Buildx 的 Docker，以及能导出多平台镜像的镜像存储（containerd 镜像存储，或 `docker-container` 构建器）。

```text
dist/releases/v0.1.0/
  veilpost-v0.1.0-install.sh
  veilpost-v0.1.0-deploy.tar.gz
  veilpost-v0.1.0-agent-linux-amd64.tar.gz
  veilpost-v0.1.0-agent-linux-arm64.tar.gz
  manifest.json
  SHA256SUMS
dist/images/v0.1.0/
  veilpost-backend.oci.tar
  veilpost-proxy.oci.tar
```

- `veilpost-backend` 和 `veilpost-proxy` 分别由 `docker/backend/Dockerfile` 和 `docker/proxy/Dockerfile` 为 `linux/amd64` 与 `linux/arm64` 构建，各自输出为含一个多架构索引的 OCI 归档。基础镜像按多架构索引摘要固定；构建阶段在构建平台上交叉编译，无需模拟。后端以非特权用户运行，并写入版本和提交号（`veilpost-api --version`）；代理是附带前端生产构建的 Caddy。
- 部署包包含按索引摘要固定两个镜像的 `compose.yaml`、`veilpost` 管理脚本、`install.sh`，以及作为 `README.md` 的[安装说明](install.zh-CN.md)（英文）。`veilpost-VERSION-install.sh` 是写入了部署包 SHA-256 的同一安装脚本：它下载所属版本的部署包，校验后再使用。
- 两个代理程序包包含无 CGO 依赖的 Linux `veilpost-agent` 及其说明，在节点服务器上使用；同样写入版本、提交号，运行 `./veilpost-agent version` 查看。
- `manifest.json` 记录版本、提交、提交时间、工作区状态、各资产的 SHA-256，以及各镜像的仓库和摘要；`SHA256SUMS` 同时校验四个资产和 manifest。
- 归档使用排序后的文件、固定权限和提交时间，不携带机器路径、文件所有者或生成时间；拒绝打包符号链接。镜像层同样使用提交时间。
- 只打包明确列出的文件，不包含 `.env`、运行记录、VPN 配置副本或密钥。

镜像发布到 `ghcr.io/OWNER/veilpost-backend` 和 `ghcr.io/OWNER/veilpost-proxy`，其中 `OWNER` 是 `GITHUB_REPOSITORY` 所有者的小写形式（未设置时为 `wheakerd/veilpost`）；`VPN_IMAGE_NAMESPACE` 可指定其他镜像仓库路径。

本地允许从未提交的工作区生成预览产物，但 manifest 会标记 `dirty: true`，发布脚本拒绝上传。CI 打包要求工作区干净，且版本标签指向当前 HEAD。已有输出目录不会覆盖；需要重复验证同版本时可指定其他被忽略的目录，例如：

```bash
RELEASE_DIR=.runtime/release-preview IMAGE_DIR=.runtime/image-preview make release VERSION=v0.1.0-rc.1
```

不经镜像仓库试用预览版时，用 `docker load -i` 加载归档，再运行部署包中的 `install.sh`；加载的镜像带有 `compose.yaml` 固定的摘要。

## GitHub Actions

### CI

`.github/workflows/ci.yml` 在分支 push、Pull Request、手动触发时执行，也供发布流程复用。使用 Ubuntu 24.04、仓库固定版本工具链和 Playwright Chromium，执行：

1. `make install` 安装锁定依赖。
2. 安装 Chromium 及运行器上的浏览器系统依赖。
3. 使用固定版本 actionlint 检查工作流。
4. `make check` 和 `make build`。
5. 失败时保留浏览器诊断产物 7 天。
6. 使用一次性 Compose 环境检查认证和数据持久化。
7. 构建生产镜像，用 `deploy/install.sh` 安装为一次性项目 `veilpost-ci-prod`，并用 `scripts/production-smoke.py` 检查：使用初始化令牌完成首次初始化、代理的路由和安全响应头、代理重启后的重新配置、宿主机无法访问内部网络，以及域名绑定。域名测试中，脚本用 Go 构建仅供测试的 `app/backend/tests/stack/seedcert`，把临时 CA 为 `console.veilpost.test` 签发的证书写入已停止的后端数据卷，运行 `veilpost bind-domain` 和 `unbind-domain`，并检查：`bind-domain` 对未被证书覆盖的域名失败、只在 443 端口提供 HTTPS、代理出示所写入的证书（代理重启后也是如此）、HSTS、拒绝 IP 访问、私钥不落入代理的文件、`CERTIFICATE_IN_USE`、绑定域名期间拒绝 `set-port`，以及 `unbind-domain` 恢复 IP 访问。CI 的 `production` 任务会安装 Go 以构建该程序。它要求 `127.0.0.1` 上的 443 端口空闲。若主机的 443 端口有应答但没有进程在其上监听（例如被 NAT 重定向占用），本地运行可设置 `VPN_SMOKE_HTTPS_PORT=PORT`：脚本只在一次性安装中把域名发布到该端口，并报告未验证 443 端口的发布。若有进程在 443 端口监听，`veilpost bind-domain` 会像在真实主机上一样拒绝绑定，该变量也无济于事。CI 从不设置它，随发布提供的 `veilpost` 管理脚本也不读取它。

GitHub Actions 从 `.github/workflows/` 发现工作流 YAML。适配其他 CI 平台时，在运行器上安装仓库指定版本的工具链和 Playwright Chromium，再从仓库根目录运行 `make install`、`make check` 和 `make build`。支持 Docker 的运行器还可执行一次性 Compose 冒烟检查。

### 自动发布

`.github/workflows/release.yml` 由推送 `v*` 标签触发；不符合上述版本格式的标签会失败，不会发布。

1. 复用完整 CI，通过后才进入打包。
2. 从标签对应的干净 checkout 构建两个镜像归档、部署包、独立安装脚本和两个架构的节点代理，上传为临时 Actions artifact。
3. 独立发布 job 下载产物，重新检查清单、SHA-256、镜像摘要、版本与标签提交一致性。
4. 登录 GitHub Container Registry，用 `skopeo copy --all --preserve-digests` 以版本标签推送每个镜像归档，并检查镜像仓库提供的正是构建出的摘要。版本标签已指向其他摘要时发布中止；已指向相同摘要时保持不变。
5. GitHub CLI 创建 Release 并附加全部六个文件（四个资产、`manifest.json` 与 `SHA256SUMS`），生成发布说明。带 `-rc.1` 等后缀的版本发布为 prerelease，不标记 Latest。

所有外部 Actions 固定到完整 commit SHA，并在注释记录版本。检查与打包 job 只有 `contents: read`；只有发布 job 获得 `contents: write` 和 `packages: write`，且仅其登录镜像仓库与发布步骤设置 `GH_TOKEN`。使用 GitHub 自动提供的 `GITHUB_TOKEN`，无需添加个人访问令牌。仓库或组织必须允许这些 Actions 以及所请求的权限。

GitHub 在首次发布时把两个软件包创建为私有。请在软件包设置中把两者设为公开（或为安装主机配置镜像仓库登录），否则主机上的 `docker compose pull` 会失败。

先提交代码与工作流，并把对应提交推送到仓库，再创建和推送版本标签：

```bash
git tag -a v0.1.0 -m "Release v0.1.0"
git push origin refs/tags/v0.1.0
```

自动化不会创建或移动 Git 标签，不覆盖已有 Release，也不会把镜像标签改指到其他摘要。GitHub CLI 先创建草稿、上传资产，成功后公开；若上传中断留下草稿，需要人工核对并清理该失败草稿后再重跑，避免覆盖已有版本。

## 本地发布前校验

在干净、已打版本标签的提交上生成发布产物后，可以进行完全本地的发布前检查：

```bash
VERSION=v0.1.0 GITHUB_REPOSITORY=wheakerd/veilpost \
  python3 scripts/publish.py --dry-run
```

该命令既不联系镜像仓库也不联系 GitHub；它同时按清单检查镜像归档。实际手动发布使用 `GITHUB_REPOSITORY=wheakerd/veilpost make publish VERSION=v0.1.0`，需要已登录 `ghcr.io` 且有权写入软件包的 `skopeo`，以及已登录的 GitHub CLI 或有适当权限的 `GH_TOKEN`；远端标签必须已存在。

本地检查不能证明 GitHub 托管运行器已成功运行，也不能证明镜像已到达镜像仓库。首次远端发布仍需在提交并推送工作流后，检查 Actions 执行结果、两个软件包及 Release 附件。
