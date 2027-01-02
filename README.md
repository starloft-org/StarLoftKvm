# StarLoft KVM 云服务器被控端

Linux KVM/QEMU 宿主机被控端。主动通过 WSS 连接主控，使用 `virsh`/`virt-install` 管理 libvirt 虚拟机，`qemu-img` 创建 qcow2 差分盘，`cloud-init` 配置实例独立公网 IPv4、网关、DNS、MAC 和初始密码。

**不包含 NAT、端口转发或共享 IP。宿主机公网 IP 独立配置，不占用实例 IP 池。** 主控的区域、产品、参数绑定、计费和 IP 分配尚未对接；本项目先实现被控端协议和宿主机能力。

## 已实现

- WebSocket 反连、Authorization Bearer 认证、心跳、断线指数退避重连。
- `create`、`start`、`stop`、`reboot`、`destroy`、`delete`、`status`、`sync`、`reinstall`、`pull-image`、`usage-query`。
- 单实例串行锁、建机并发限制、本地持久化指令回执；同一 `cmd_id` 重试返回原结果。
- 多公网 IP（1-10 个）：每个地址一张独立 virtio 网卡，NoCloud network-config v2 按 MAC 生成 ethN，仅主网卡配置默认路由与 DNS；全部地址逐个做 IP 冲突检测。
- 多数据盘（0-10 块）：系统盘为基于母镜像的 qcow2 差分盘，数据盘为独立 qcow2 空盘（`data-1.qcow2`、`data-2.qcow2`…），全部以 virtio 盘挂载；重装、回滚、删除覆盖实例目录内全部磁盘。
- qcow2 backing file，母镜像只读复用；失败清理实例半成品，不删除母镜像。
- 检查实例路径、镜像文件名、MAC、网关、IP 冲突及宿主机 IP 冲突；校验系统盘与数据盘容量之和等于 `total_disk_gb`、`ips` 数量与 `ip_count` 一致、MAC/地址互不重复且 primary 恰好一个。
- `create` 成功回执、`status` 回执与心跳实例列表携带实际交付清单 `resources`（磁盘与公网地址/MAC），供主控核对盘数、容量与地址；`pending_confirm` 回执不携带清单。
- 本地用量历史：宿主机与全部实例都在每 5 分钟边界（每小时 0/5/10/…/55 分）采集一次 CPU、内存、磁盘 I/O 与网络。数据按天追加到 `state_dir/usage/` 下的 JSONL 文件，断线期间仍持续采集；主控查看时通过 `usage-query` 指令按时间范围读取，不在主控落库。
- `pull-image` 携带主控签发的短期拉取令牌从镜像服务器下载母镜像到 `image_dir`，校验大小、SHA256 和 qcow2 格式后原子落盘；同名文件摘要相同则复用，摘要不同则拒绝覆盖。
- systemd 托管；安装器可选沿用 `images.json` 从 GitHub HTTPS URL 下载镜像并校验，同名冲突规则与 `pull-image` 一致（每个版本用独立文件名）。
- `fetch-images.sh` 只更新母镜像：只检查下载与校验依赖，不安装软件包、不启用或重启服务、不改写已安装配置。
- 安装器先检查自身启动所需工具，再安装并逐项验证其余依赖（qemu-img、libvirt、virt-install、cloud-image-utils、iputils 版 arping、python3、curl）。
- 安装目录可由 `INSTALL_PREFIX` 指定，systemd 单元按实际路径渲染；默认安装结果与仓库模板一致。
- Ubuntu/netplan 宿主机上，安装器在网桥缺失或不健康时创建/修复公网网桥并迁移宿主机 IPv4。

## 环境要求

- x86_64 Linux；Ubuntu 22.04/24.04、Debian 12、Rocky/AlmaLinux 9。
- BIOS 已启用 Intel VT-x/AMD-V，`/dev/kvm` 可用。
- libvirt、QEMU、virt-install、cloud-image-utils、arping（必须是 iputils 实现）；安装器先装包再逐项验证。
- 虚拟机统一使用 q35 + 传统 BIOS（SeaBIOS）启动，不需要 UEFI/OVMF；母镜像需支持 BIOS 引导。
- 公网 Linux Bridge（默认 `br-public`）、宿主机独立公网 IP 和上联网络；Ubuntu 22.04/24.04 上安装器可自动创建网桥，其他网络管理方式需运维预先配置。
- 区域内所有宿主机均可直接使用该区域 IP 池的公网地址和网关。
- 云镜像支持 cloud-init NoCloud、virtio 磁盘和 virtio 网卡。第一期只支持 Linux。
- Agent 以 root 运行，用于 system libvirt；不要运行在非受信宿主机。

## 构建

要求 Go 1.26+：

```bash
go test ./...
go vet ./...
make build
# 产物：./starloft-server-agent（Linux amd64，无 CGO）
```

## 镜像

母镜像为 qcow2，由独立的 StarLoft 镜像服务器（`starloft-image-server`）托管。主控后台「镜像管理」把新 qcow2 上传到镜像服务器后：

- 在宿主机详情页「镜像」逐个点击拉取，或在镜像页勾选镜像后批量同步宿主机；
- 主控下发 `pull-image` 指令（参数含 `token`，为主控签发的短期拉取令牌），宿主机下载时以 `Authorization: Bearer <token>` 请求镜像服务器；镜像服务器验签通过才返回文件。宿主机随后校验 `size_bytes`、`sha256` 和 qcow2 格式，成功后才原子替换到最终文件名；
- 拉取令牌由主控与镜像服务器共享的管理 Token 签名，绑定镜像文件名与宿主机 ID，默认 2 小时有效；令牌缺失、过期、文件名不匹配或签名无效时镜像服务器返回 401。宿主机与主控需同步升级，旧版宿主机无法通过新的下载鉴权；
- 已存在且 SHA256 相同的母镜像直接复用；已存在但内容不同则拒绝覆盖，避免破坏引用母镜像的已有实例差分盘；
- 不同版本必须使用不同文件名。主控 `create.image_path` 只传文件名，例如 `ubuntu-24.04.qcow2`，不传 URL、绝对路径或其他目录。

旧的 `images.json` + `fetch-images.sh` 方式保留作兼容：安装时显式传入第三个参数 `images.json` 才会从 GitHub HTTPS URL 下载并校验。新部署不传清单即可，镜像通过后台镜像服务器拉取。更新镜像后仅影响新实例；已有差分盘不应改变 backing file。

兼容清单的下载规则（安装器与 `fetch-images.sh` 共用同一实现，行为与 `pull-image` 一致）：

- 先完整解析清单并检查退出码，任一字段非法则整批失败，不会先落盘前几项；
- 每条先校验目标文件：同名且 SHA256 相同直接复用、不重复下载；同名但摘要不同拒绝覆盖并保留原文件，不同版本必须使用独立文件名；
- 全部条目通过校验后才下载到 `image_dir` 下的隐藏临时文件，逐项校验 SHA256、可选 `size`（字节）和 qcow2 格式，全部成功后再逐个原子改名。

`fetch-images.sh` 只做镜像更新：不安装或升级软件包、不启用或重启 `starloft-server-agent`、不改写已安装的 `config.json` 与 systemd 单元，更新前后服务状态不变。

母镜像制作建议：使用发行版官方 GenericCloud qcow2；通过 `virt-customize` 等可信流程安装必要组件，完成清理后关机；检查镜像内 cloud-init、SSH 和 DHCP 不会覆盖 NoCloud 的固定网络。不要把母镜像直接用于实例写入。

## 安装

### 一条命令：下载 + 编译 + 安装（全新宿主机）

在宿主机以 root 执行（或 `curl ... | sudo bash`）：

```bash
curl -fsSL https://raw.githubusercontent.com/starloft-org/StarLoftKvm/main/scripts/quick-install.sh | sudo bash
```

引导脚本 `scripts/quick-install.sh` 会自动完成：

1. 下载源码到 `/root/StarLoftKvm`（优先直连 GitHub 归档；失败后直连 raw 逐文件，再尝试 jsDelivr 兜底；已有 `config.json` 不会被覆盖）；
2. 检测 Go 版本，缺少 Go 1.26+ 时下载官方 Go 1.26.0（校验 SHA256）并安装；
3. 编译 `starloft-server-agent`；
4. 调用 `scripts/install.sh` 进入交互式安装（输入 host_code、Agent Token、公网 IP 等，见下文）。

再次运行同一命令即升级（沿用 `/home/agent/config.json`）。重新输入参数：

```bash
curl -fsSL https://raw.githubusercontent.com/starloft-org/StarLoftKvm/main/scripts/quick-install.sh | sudo bash -s -- --reconfigure
```

可选环境变量：`STARLOFT_KVM_REF`（默认 `main`，可填 tag/commit）、`STARLOFT_KVM_VERSION`（写入 `hello.agent_version` 的版本号，默认 `1.3.0`）、`STARLOFT_KVM_DIR`（默认 `/root/StarLoftKvm`）、`STARLOFT_GO_VERSION`（默认 `1.26.0`）、`STARLOFT_GOPROXY`、`STARLOFT_CDN_BASE`。引导脚本需要宿主机能访问 GitHub（jsDelivr 仅作兜底）与 Go 下载源。

### 仓库内安装（已 clone 并 make build）

仓库根目录先构建好二进制（`make build`，产物 `./starloft-server-agent`），然后一条命令：

```bash
chmod +x scripts/*.sh
sudo ./scripts/install.sh
```

首次安装（没有可沿用的配置）会进入交互式安装，逐项询问并生成 `/home/agent/config.json`（0600）：

| 提示 | 说明 |
|---|---|
| 宿主机编码 host_code | 后台「服务器 → 宿主机」里的宿主机编码 |
| Agent Token | 后台创建或轮换宿主机时显示的 32 位十六进制 Token（输入不回显） |
| 宿主机公网 IPv4 | 自动探测默认路由源地址作为默认值，回车接受或手工输入 |
| 公网网桥名 | 默认 `br-public`，回车接受 |
| 最大实例数 | 默认 `50`，回车接受 |

主控地址已锁定为 `wss://api.starloft.cn/api/v1/server/agent/ws`：交互安装不询问，也不能改成其它域名；安装器与被控端 `config.Load` 都会校验 `master_url` 必须是以 `starloft.cn` 为后缀的 `wss://` 地址。确认参数后自动完成依赖安装、配置写入、二进制安装、systemd 服务和网桥配置。

- 已有安装时再次执行 `sudo ./scripts/install.sh` 会自动沿用 `/home/agent/config.json`，无需交互（用于升级二进制/配置）。
- `sudo ./scripts/install.sh --reconfigure`：忽略已有配置，重新交互输入参数。
- 交互参数也可用环境变量预先提供（无人值守）：`STARLOFT_HOST_CODE`、`STARLOFT_AGENT_TOKEN`、`STARLOFT_PUBLIC_IP`、`STARLOFT_BRIDGE`、`STARLOFT_MAX_INSTANCES`、`STARLOFT_DISK_DIR`、`STARLOFT_IMAGE_DIR`、`STARLOFT_STATE_DIR`；`STARLOFT_ASSUME_YES=1` 跳过确认。
- 仍支持显式配置：`sudo ./scripts/install.sh ./config.json ./starloft-server-agent`（`master_url` 同样受 `starloft.cn` 域名锁定约束）。

安装器安装依赖、配置、二进制和 systemd 服务，并保证网桥就绪；**不配置 NAT**。默认不下载母镜像，由后台镜像服务器下发拉取。Ubuntu/netplan 宿主机上若 `config.bridge` 不存在或不健康，安装器会自动创建/修复网桥并迁移宿主机公网 IP（见下节）；其他发行版或网络管理方式仍需运维预先配置网桥。

安装顺序与检查点：

1. 只用 bash/coreutils 与包管理器做启动检查，缺 `qemu-img`/`curl`/`python3` 等不会提前退出，先装包再逐项验证（`qemu-img`、`virsh`、`virt-install`、`cloud-localds`、`arping`、`python3`、`curl`、`sha256sum`、`systemctl`）。
2. Debian/Ubuntu 安装 `iputils-arping`（不是同名的 `arping` 包），RHEL 系由 `iputils` 提供；自检 `arping -V` 输出包含 `iputils`，否则报错退出。被控端使用 iputils 的 `-D` 语义做地址冲突检测（0=空闲、1=已占用、≥2=工具错误）。
3. 解析配置后在写入前检查旧版本数据、镜像清单与网桥，任一步失败都不会改动已有文件与已安装配置。

`INSTALL_PREFIX`（默认 `/home/agent`）可指定程序与配置目录。安装器按实际安装目录与 `config` 中的 `disk_dir`/`image_dir`/`state_dir` 渲染 systemd 单元（`ExecStart`、`-config`、`ReadWritePaths` 等），使服务启动的二进制与配置同自检完全一致；默认路径下渲染结果与 `deploy/starloft-server-agent.service` 逐字节相同。

默认路径：程序与配置在 `/home/agent`（二进制 `/home/agent/starloft-server-agent`、配置 `/home/agent/config.json`、元数据与回执 `/home/agent/state`、网桥备份 `/home/agent/network-backup`），实例在 `/home/instance`，母镜像在 `/home/images`。`/home` 应是独立的数据分区；因为服务模板已设 `ProtectHome=false`，`/` 根分区仍需保留足够的系统空间（建议 20–30 GB）。

### 公网网桥（Ubuntu / netplan 自动创建）

`config.bridge` 不存在或不健康时，`install.sh` 在配置与依赖准备完成后调用 `scripts/setup-bridge.py`：

- 自动探测唯一 IPv4 默认路由所在的上联网卡、该网卡上唯一的全局 IPv4（必须等于 `config.public_ip`）、网关、当前 DNS 和 MAC。只迁移 IPv4 与默认路由。
- 写入 `/etc/netplan/99-starloft-bridge.yaml`：宿主机 IPv4、默认路由、DNS 迁移到网桥，原网卡作为桥端口；网桥沿用原网卡 MAC；不启用 STP。
- 写文件前按 netplan 的多文件合并规则分析全部配置：原网卡在合并结果里仍保留地址或默认路由时，先备份并移走只描述该网卡的原配置文件（cloud-init 生成的配置同时写入 `/etc/cloud/cloud.cfg.d/99-starloft-netplan.cfg` 停用其网络渲染），无法安全停用则不写任何文件。
- 上联网卡是 DHCP 动态地址时保留 DHCP 模式（网桥 `dhcp4: true`，不把租约地址写死）。
- 应用前执行 `netplan generate` 检查，应用后检查网桥地址、桥端口和默认路由。
- 应用前安排 systemd 定时器：默认 **600 秒**内未执行 `--confirm` 就自动恢复原配置；生成、应用或校验任一步失败会立即回滚。
- 自动创建目前只支持 netplan（Ubuntu 22.04/24.04）。Debian 12、Rocky/AlmaLinux 9 等其它网络管理方式仍需运维预先配置网桥。

网桥健康由 `setup-bridge.py --verify` 判定（只读，不改网络、不写 netplan）。安装器先校验再决定是否重配，因此回滚残留的空桥（目录存在但没有上联/地址/默认路由）不会被误判为已就绪：

```bash
sudo python3 scripts/setup-bridge.py --verify --config config.json
# 退出码 0=已就绪、3=未就绪（stderr 给原因，安装器会重新配置）、1=环境错误（读不到 config、ip 不可用、非 Linux）
# 加 --json 输出 {ready,bridge,reason,ports,addresses,gateways,pending,checked_at,state_file}
```

状态同时写入 `/home/agent/network-backup/bridge-state`（`STATE=ready|not-ready|rolled-back|rollback-unconfirmed`），仅用于排障，判据以退出码为准。

环境变量：`STARLOFT_SETUP_BRIDGE=0` 关闭自动创建（网桥必须已存在且 `--verify` 通过）；`STARLOFT_BRIDGE_WATCHDOG=秒` 调整自动回滚时间（默认 600，0 关闭自动回滚）；`STARLOFT_DATA_MIGRATE=1` 迁移旧数据目录（见升级小节）；`STARLOFT_NETWORK_BACKUP_DIR` 覆盖网桥备份与待确认标记目录（默认 `/home/agent/network-backup`，需与 setup-bridge.py 一致）。

也可以先用 `--dry-run` 查看识别结果和将写入的配置：

```bash
sudo python3 scripts/setup-bridge.py --config config.json --dry-run
sudo python3 scripts/setup-bridge.py --config config.json
# 另开 SSH 确认可登录后执行（路径中的时间目录见脚本输出）
sudo python3 /home/agent/network-backup/<时间>/rollback.py --confirm
# 或立即回滚（不确认则等待自动回滚）
sudo python3 /home/agent/network-backup/<时间>/rollback.py --rollback /home/agent/network-backup/<时间>
```

上联网卡不是唯一默认路由、网卡上有多个 IPv4、存在全局 IPv6 地址或额外非默认 IPv4 路由、`public_ip` 不在上联网卡上时会拒绝执行，以免丢失现有配置；可显式指定 `--uplink`、`--address IP/前缀`、`--gateway`、`--dns`，确认覆盖已有地址、路由或非本脚本生成的 netplan 文件时加 `--force`。原 netplan 文件、脚本副本与状态保存在 `/home/agent/network-backup/`；安装结束时若配置仍待确认，会再次打印确认命令。

配置项：

| 字段 | 说明 |
|---|---|
| `master_url` | 主控 WebSocket 地址，固定 `wss://api.starloft.cn/api/v1/server/agent/ws`（域名锁定 `starloft.cn`） |
| `host_code` | 后台宿主机唯一编码 |
| `agent_token` | 后台生成密钥 |
| `public_ip` | 宿主机独立公网 IPv4，仅标识与冲突校验 |
| `bridge` | 公网网桥名，默认 `br-public`；Ubuntu 上不存在时会自动创建 |
| `disk_dir` | 实例系统盘、cloud-init 目录 |
| `image_dir` | 母镜像目录（`pull-image` 从镜像服务器下载到这里） |
| `state_dir` | 实例元数据、指令回执、本地用量历史（`usage/`） |
| `max_instances` | 最大实例数，主控也应执行容量限制 |
| `heartbeat_seconds` | 5–300，建议 15 |
| `create_concurrency` | 1–8，默认 1 |
| `stop_timeout_seconds` | ACPI 正常关机等待时限 |

配置和实例元数据含敏感信息，权限均为 0600。日志不打印 Token 或实例密码。卸载 `sudo ./scripts/uninstall.sh` 不删除实例或母镜像。

### 从旧版本升级（数据在 /var/lib/starloft-server）

`6cec22b` 及更早的默认数据在 `/var/lib/starloft-server/{instances,images,state}`，配置在 `/etc/starloft-server-agent/config.json`；新版默认改为 `/home/agent/state`、`/home/instance`、`/home/images`。直接用新版模板覆盖会让被控端读空的新目录，存量实例从心跳里消失。安装器因此按以下顺序处理：

1. 识别既有安装：`$INSTALL_PREFIX/config.json`、`/home/agent/config.json`、`/etc/starloft-server-agent/config.json`、`/usr/local/bin/config.json`，以及旧数据目录 `/var/lib/starloft-server`。`config.image_dir` 是准，不再要求等于 `IMAGE_DIR`（只有显式设置且不一致时才报错）。
2. 本次配置的数据目录与既有数据不同、且既有目录里有数据时，**默认沿用原数据目录**（不切换、不移动原文件），并把沿用的路径写进新安装的 `config.json`，同时打印开关说明。
3. 需要真正迁移时加 `STARLOFT_DATA_MIGRATE=1`（目标目录必须为空）：先把清单与元数据备份到 `$INSTALL_PREFIX/data-migration/<时间>/`，再平移目录，改写实例记录里的绝对磁盘路径，最后核对并打印结果——实例号、系统盘、母镜像、指令回执数量与引用是否齐全，任一项不符立即停止并保留备份。
4. 两处目录都有数据且不同时拒绝自动处理，需人工确认归属。

升级步骤（替换二进制即可，配置与数据不动）：

```bash
sudo ./scripts/install.sh /home/agent/config.json ./starloft-server-agent   # 沿用已安装配置与数据目录
systemctl status starloft-server-agent
/home/agent/starloft-server-agent -config /home/agent/config.json -check
```

网桥相关注意：静态地址主机首次创建网桥时，会备份并移走只描述上联网卡的原 netplan 文件，同时停用 cloud-init 的网络渲染；此后 cloud-init 不再覆盖 netplan。DHCP 主机保留 `dhcp4: true` 由 DHCP 续租。升级后先用 `setup-bridge.py --verify` 核对上联、桥地址与默认路由，再决定是否批量部署。

## 主控协议

入口：

```text
GET /api/v1/server/agent/ws?host_code=kvm-cn-sh-01
Authorization: Bearer <agent_token>
```

一帧一个 JSON。Agent 上线发送：

```json
{"type":"hello","payload":{"agent_version":"1.3.0","hostname":"kvm-01","public_ip":"192.0.2.10","cpu_cores":32,"mem_mb":0,"disk_gb":0,"max_instances":50,"hypervisor":"KVM/QEMU (libvirt/virsh)"}}
```

`mem_mb` 待主控对接时可从 Agent 心跳补充；目前心跳包含实际 `mem_used_mb`、`disk_used_gb`、`cpu_usage` 和实例列表。

主控建机指令：

```json
{
  "type": "command",
  "payload": {
    "cmd_id": "cmd-unique-001",
    "action": "create",
    "instance": "1767348199123456",
    "params": {
      "hostname": "example-vm",
      "vcpu": 2,
      "mem_mb": 2048,
      "disk_gb": 40,
      "total_disk_gb": 100,
      "data_disks": [60],
      "ip_count": 2,
      "ips": [
        {"ip": "203.0.113.20", "prefix_length": 24, "gateway": "203.0.113.1", "dns": ["223.5.5.5", "1.1.1.1"], "mac_address": "52:54:00:12:34:56", "primary": true},
        {"ip": "203.0.113.21", "prefix_length": 24, "gateway": "203.0.113.1", "dns": ["223.5.5.5", "1.1.1.1"], "mac_address": "52:54:00:12:34:57", "primary": false}
      ],
      "image_path": "ubuntu-24.04.qcow2",
      "public_ip": "203.0.113.20",
      "prefix_length": 24,
      "gateway": "203.0.113.1",
      "dns": ["223.5.5.5", "1.1.1.1"],
      "mac_address": "52:54:00:12:34:56",
      "username": "root",
      "password": "每实例强随机密码",
      "skip_ip_check": false
    }
  }
}
```

`instance` 是 libvirt domain 名：以小写字母或数字开头，仅小写字母、数字、连字符，最长 48 字符；主控新实例号为 16 位纯数字，历史 `srv...` 实例号继续兼容。`bridge` 可以省略，Agent 使用本机配置；若传入则必须匹配。建机默认 `arping -D` 在公网网桥检测 IP 冲突；机房禁止此检测时，主控需显式传 `skip_ip_check=true`，此时必须由交换机/IPAM 防重复分配。

多盘与多地址约定：

- `disk_gb` 是系统盘容量；`data_disks` 是数据盘容量列表（GB，最多 10 块，每块 > 0）；`total_disk_gb` 提供时必须等于系统盘与全部数据盘容量之和，未提供时由被控端按盘清单求和。
- `ips` 是公网地址清单（1-10 个）：每项含 `ip`、`prefix_length`、`gateway`、`dns`、`mac_address`、`primary`，`primary` 恰好一个。主地址归一后固定排第一作为 eth0；`ip_count` 提供时必须等于 `ips` 数量。
- 顶层 `public_ip`、`mac_address` 必须与 `ips` 中 `primary` 的主地址一致，不一致直接拒绝建机；`prefix_length`、`gateway`、`dns` 以主地址为准归一。
- 兼容旧请求：不传 `ips` 时由顶层主地址合成 1 个地址；不传 `data_disks`/`total_disk_gb` 时按旧单系统盘行为处理。

回执：

```json
{"type":"cmd_result","payload":{"cmd_id":"cmd-unique-001","action":"create","ok":true,"data":{"instance_no":"1767348199123456","state":"running","public_ip":"203.0.113.20","mac_address":"52:54:00:12:34:56","resources":{"disks":[{"name":"system.qcow2","role":"system","size_gb":40},{"name":"data-1.qcow2","role":"data","size_gb":60}],"ips":[{"ip":"203.0.113.20","mac_address":"52:54:00:12:34:56","primary":true},{"ip":"203.0.113.21","mac_address":"52:54:00:12:34:57","primary":false}]}}}}
```

成功回执、`status` 回执与心跳实例列表中的 `resources` 是实际交付清单：`disks` 列出 `system.qcow2`（`role=system`）与各 `data-N.qcow2`（`role=data`）及容量，`ips` 列出地址、MAC 与主地址标记。实例元数据缺失或清单不完整时心跳不带 `resources`；`pending_confirm` 回执只含 `pending_confirm` 与 `instance_no`，不伪造成功清单。

其他指令均使用同一信封，参数为空对象 `{}`。`sync` 返回本 Agent 管理的全部实例；不枚举或操作宿主机上的其他 libvirt VM。`reinstall` 使用本机保存的原始镜像、规格和网络参数重建，是**不可恢复的数据清空操作**，主控需二次确认。

用量查询指令（不需要 `instance`）：`action=usage-query`，`params={scope:"host"|"instance", instance_no?, from, to, live?}`（`from/to` 为 Unix 秒）。`live=true` 时直接采集当前指标返回一条、不读写历史文件；否则读取 `state_dir/usage/` 本地文件后返回 `data.host[]` 或 `data.instances[]`，每项含 `timestamp` 及 CPU、内存、磁盘 I/O、网络指标。宿主机文件为 `usage/host/YYYY-MM-DD.jsonl`，实例文件为 `usage/instances/<实例号>/YYYY-MM-DD.jsonl`，不自动清理。

宿主机镜像拉取指令（不需要 `instance`）：

```json
{
  "type": "command",
  "payload": {
    "cmd_id": "cmd-pull-001",
    "action": "pull-image",
    "instance": "",
    "params": {
      "file": "ubuntu-24.04.qcow2",
      "url": "https://img.example.com/images/ubuntu-24.04.qcow2",
      "sha256": "64 位小写 hex",
      "size_bytes": 607000000
    }
  }
}
```

成功回执的 `data` 包含 `file`、`sha256`、`size_bytes`、`status: ready` 和 `already_present`。`url` 只接受 http/https；生产应使用 HTTPS。拉取失败会回滚临时文件，不留下半成品；拉取超时（被控端 60 分钟）由主控将宿主机镜像状态置为失败。

## 运维

```bash
systemctl status starloft-server-agent
journalctl -u starloft-server-agent -f
/home/agent/starloft-server-agent -config /home/agent/config.json -check
# 旧方式（可选）：按 images.json 重新拉取母镜像（只更新镜像，不装包、不动服务与配置）
# sudo ./scripts/fetch-images.sh [config.json] [images.json]
# 自定义安装目录：INSTALL_PREFIX=/opt/starloft sudo ./scripts/fetch-images.sh
```

脚本改动可用隔离测试回归（不改本机系统路径，命令全部用 PATH 桩模拟；测试才用的 `STARLOFT_INSTALL_TESTING`、`STARLOFT_SYSTEMD_DIR`、`STARLOFT_OS_RELEASE`、`STARLOFT_SETUP_BRIDGE_SCRIPT` 等覆盖项生产不要设置）：

```bash
bash scripts/tests/install_test.sh
```

## 当前边界

- 需要主控按新 endpoint 实现服务；不能直接使用现有 `/api/v1/agent/ws` 的 CD Host 模型。
- 不保证 cloud-init 完成 SSH 启动；`create` 成功表示 VM 已创建并启动。主控后续可增加 guest-agent 在线探测。
- 未实现动态 CPU/内存调整、带宽限速、VNC、快照、迁移、Windows 和直接重置密码。
- 删除/reinstall 会物理清理对应实例目录；IP 是否重新可售由主控在收到成功回执后决定。
- 已在本机通过 Go 单测、vet 和 Linux amd64 编译。仍需在真实 KVM 宿主机、目标网段和镜像服务器上执行集成验收。
