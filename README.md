# xboard-node-u

基于 [Xboard-Node](https://github.com/cedar2025/Xboard-Node) 的双内核节点后端，支持 Xboard 面板的机器模式、单节点模式，以及无面板独立运行。

| 内核 | 当前源码内置版本 |
| --- | --- |
| sing-box | 1.14.9（含 Xboard 兼容补丁） |
| Xray-core | 26.11.9（含 Xboard 兼容补丁） |

节点与 Xboard-u 面板协商使用批次流量上报，接入未提供该功能的面板时仍可使用旧协议。已安装节点可运行 `xboard-node -v` 查看实际内置的内核版本。

两套内核已嵌入程序，无需另装内核。历史版本 v2.4.7 内置 sing-box 1.14.7。

## 二次开发功能

[v2.4 起的二次开发功能说明](docs/v2.4%20-%20lastest%20二次开发功能说明.md)\
[v1.0 - v2.3 二次开发功能说明](docs/v1.0%20-%20v2.3%20二次开发功能说明.md)

- [v2.5.0](docs/releases/v2.5.0.md) 升级至 sing-box 1.14.9，改进本地规则集监听、设备限制统计和多实例绑定，补充独立运行示例。
- v2.4.2 新增带回执的流量批次上报、机器子节点切换 XHTTP 时自动改用 Xray，并加固授权热更新、升级校验、证书续签与 VLESS TCP 限速。
- v2.3.0 新增 [HY2 端口跳跃与自动转发](docs/HY2-PORT-HOPPING.md)，两种内核、三种运行模式共用范围管理及规则清理。
- v2.2.1 同步 Xray-core 官方最新正式版 **26.11.9**。
- v1.1.0 新增 Xray Fallback 回落功能。
- v1.0.2 同步 **Xray-core v26.10.31 紧急安全更新**。
- v1.0.1 新增 Alpine Linux / OpenRC 独立安装器；无 systemd 的 LXC 可直接安装。两种系统统一使用 `xbctl` 管理。
- v1.0.0 整合 sing-box 和 Xray 最新版内核，支持机器模式、单节点接入面板及无面板裸核运行。

## Linux systemd 安装

适用于使用 systemd 的 Debian、Ubuntu 等 Linux 系统。

```bash
curl -fsSL https://github.com/Toto0912/xboard-node-u/releases/latest/download/install.sh | sudo bash -s -- --interactive
```

## Alpine Linux / OpenRC 安装

适用于使用 OpenRC 的 Alpine Linux，包括无 systemd 的 Alpine LXC。以 root 执行：

```sh
apk add --no-cache curl ca-certificates && curl -fsSL https://github.com/Toto0912/xboard-node-u/releases/latest/download/install-alpine.sh -o /tmp/install-alpine.sh && sh /tmp/install-alpine.sh --interactive
```

## Docker Compose 配置热更新

使用仓库的 [Compose 示例](compose.yaml) 时，**直接在宿主机编辑 `./config/config.yml`**（路径相对于 `compose.yaml`）。保存后，节点会自动检测配置变化，通常无需重建容器。

新版示例挂载整个 `./config` 目录。有些编辑器保存时会用新文件替换原文件。旧版只挂载 `config.yml`，容器可能仍在读取旧文件，导致修改不生效。

**从旧版单文件挂载迁移（可选）**

1. 保留原有的 `./data` 目录。如果证书或缓存只存在容器内，先将它们复制到 `./data` 下对应的实例目录，并保留原有权限。
2. 将 `./config.yml` 复制到 `./config/config.yml`。为每个实例指定独立、可写的 `kernel.config_dir`，例如 `/etc/xboard-node/data/node-1`，并确认该目录对应宿主机的 `./data/node-1`。
3. 参照新版示例同步修改 `command` 和 `volumes`，然后在 `compose.yaml` 所在目录执行以下命令。**重建容器会中断现有连接。**

   ```sh
   docker compose up -d --force-recreate xboard-node
   ```

如果继续使用单文件挂载，遇到保存后配置未生效的情况，也可用上面的命令重建节点容器。

## 从源码构建

在 Git 检出目录中运行 `make build`，它会下载固定版本的内核、校验提交并应用补丁。

使用发行附件 `source-with-kernels.tar.gz` 时，请先用同版 `SHA256SUMS.txt` 核对归档。此包已包含打好补丁的内核。请在空目录解压，随后在含 `Makefile` 的目录执行以下命令，即可使用正式构建标签生成本机架构的节点和 `xbctl`。首次构建仍需下载其他 Go 模块。

```sh
make build-prepared
./xboard-node -v
```

两种构建都会在编译前验证四个依赖的版本、补丁及完整源码树。也可运行 `make verify-prepared` 单独检查，已准备的源码包无需 Git 或联网即可校验。校验使用 Linux 检出的原始字节，请保留 LF 换行和符号链接。遇到旧目录或校验失败时，保留原目录，在新目录重新准备对应版本。

Make 和 Docker 固定使用 `GOWORK=off GOFLAGS=-mod=readonly`，忽略外层工作区、vendor 和外部 Go 构建参数。编译节点前还会按目标平台和构建标签核对四个组件的实际包路径。离线构建需要预先缓存其他 Go 模块。单独运行 `make verify-prepared` 仅校验源码与锁定清单。

维护者更新依赖时，同步修改 `go.mod` 和 `scripts/internal/sources/verify.go`，在全新 Linux 检出中依次运行三个准备脚本，再执行 `go run ./scripts/verify-prepared -print-lock > /tmp/prepared.json`。该命令从固定 Git 提交重新检出并应用补丁。审查差异后更新 `scripts/internal/sources/prepared.json` 并运行 `make verify-prepared`。

## 配置示例

[单节点](examples/node.yml.example) · [机器模式](examples/machine.yml.example) · [无面板独立运行](examples/standalone.yml.example) · [多实例](config.yml.example)

[独立运行指南](docs/STANDALONE.md) · [SS 单节点](examples/standalone-ss-single.yml.example) · [SS 三节点](examples/standalone.yml.example) · [VLESS + Reality 或 XHTTP + TLS](examples/standalone-vless-reality.yml.example) · [AnyTLS](examples/standalone-anytls.yml.example) · [TUIC v5](examples/standalone-tuic.yml.example) · [Naive](examples/standalone-naive.yml.example) · [HY2](examples/standalone-hy2.yml.example) · [VLESS + TLS 回落](examples/standalone-vless-fallback.yml.example) · [Xray Reality 回落](examples/standalone-xray-reality-fallback.yml.example)

支持通过服务端本地 `kernel.custom_config` 自定义 DNS、出站和路由等高级配置，适用于机器、单节点及独立模式，详见 [自定义内核配置](docs/CUSTOM-CONFIG.md)。

[HY2 端口跳跃与自动转发](docs/HY2-PORT-HOPPING.md) · [独立 HY2 范围示例](examples/standalone-hy2-port-hopping.yml.example)

## 常用管理命令

以下命令以 root 执行，普通用户按需添加 `sudo`：

```sh
xbctl help       # 查看帮助
xbctl status     # 查看运行状态
xbctl version    # 查看管理工具版本
xbctl list       # 查看实例列表
xbctl start      # 启动服务
xbctl stop       # 停止服务
xbctl restart    # 重启服务
xbctl log        # 查看日志
xbctl upgrade    # 升级到最新正式版
```

执行 `xbctl upgrade` 时，在线升级会校验同一发行标签的文件，并刷新本机安装器（OpenRC 的 `install-alpine.sh`、systemd 已保存的 `install.sh`）。

使用自编译程序时，通过 `--binary` 和 `--xbctl-binary` 指定本地文件。OpenRC 离线升级还需要 `--checksums`。

systemd 节点保留绑定时，升级成功会启动服务。已移除最后一个绑定且服务已停止时，升级只更新文件，随后可重新绑定。升级失败会恢复原程序和升级前的运行状态。

OpenRC 的升级备份保存在 `/etc/xboard-node/backups/alpine-*/`，直接运行 `install.sh upgrade` 的备份保存在 `/etc/xboard-node/backups/YYYYMMDD-HHMMSS/`。确认新版运行正常后，可按日期删除旧备份子目录。systemd 的 `xbctl upgrade` 成功后会自动清理 `/usr/local/bin/` 下的 `xboard-node.bak` 和 `xbctl.bak`。

## 无面板独立运行（裸核运行）

从本地配置读取节点和用户，无需连接面板。执行 `install.sh --interactive` 或 `install-alpine.sh --interactive` 时可直接选择 **3) 无面板裸核运行**（或传入 `--mode standalone`）；安装器会直接安装程序并将 [SS 独立节点示例](examples/standalone-ss-single.yml.example) 写入 `/etc/xboard-node/config.yml`（暂不启动服务）。手动编辑配置并替换密码/协议后，执行 `xbctl enable && xbctl start` 即可运行。配置示例、客户端参数及与机器模式共存的写法见 [独立运行指南](docs/STANDALONE.md)。

## 自定义路由与出站

以下两项在 **Xboard 面板的节点配置中设置**，由面板下发到节点端；不是在本地服务器的 `config.yml` 中填写这些文档的 JSON 示例。

- [自定义路由](docs-custom-routes.md)
- [自定义出站](docs-custom-outbounds.md)

## 服务端本地高级配置

通过 `kernel.custom_config` 引用 JSON 或 YAML 文件，在服务端自定义 DNS、出站、路由等内核配置。支持机器模式、面板单节点模式及无面板独立运行。配置位置、共享方式、DNS 主备示例和字段合并规则见 [自定义内核配置指南](docs/CUSTOM-CONFIG.md)。
