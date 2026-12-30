# StarLoft KVM 云服务器被控端

Linux KVM/QEMU 宿主机被控端。主动通过 WSS 连接主控，使用 `virsh`/`virt-install` 管理 libvirt 虚拟机，`qemu-img` 创建 qcow2 差分盘，`cloud-init` 配置实例独立公网 IPv4、网关、DNS、MAC 和初始密码。

**不包含 NAT、端口转发或共享 IP。宿主机公网 IP 独立配置，不占用实例 IP 池。** 主控的区域、产品、参数绑定、计费和 IP 分配尚未对接；本项目先实现被控端协议和宿主机能力。

## 已实现

- WebSocket 反连、Authorization Bearer 认证、心跳、断线指数退避重连。
- `create`、`start`、`stop`、`reboot`、`destroy`、`delete`、`status`、`sync`、`reinstall`。
- 单实例串行锁、建机并发限制、本地持久化指令回执；同一 `cmd_id` 重试返回原结果。
- 固定公网 IP、前缀、网关、DNS、MAC 的 NoCloud network-config v2。
- qcow2 backing file，母镜像只读复用；失败清理实例半成品，不删除母镜像。
- 检查实例路径、镜像文件名、MAC、网关、IP 冲突及宿主机 IP 冲突。
- systemd 托管，安装器从 GitHub HTTPS URL 下载镜像并校验 SHA256 和 qcow2 格式。
- Ubuntu/netplan 宿主机上，安装器可在网桥不存在时自动创建公网网桥并迁移宿主机 IPv4。

## 环境要求

- x86_64 Linux；Ubuntu 22.04/24.04、Debian 12、Rocky/AlmaLinux 9。
- BIOS 已启用 Intel VT-x/AMD-V，`/dev/kvm` 可用。
- libvirt、QEMU、virt-install、cloud-image-utils、arping；安装器自动安装。
- 虚拟机统一使用 q35 + 传统 BIOS（SeaBIOS）启动，不需要 UEFI/OVMF；母镜像需支持 BIOS 引导。
- 公网 Linux Bridge（默认 `br-public`）、宿主机独立公网 IP 和上联网络；Ubuntu 22.04/24.04 上安装器可自动创建网桥，其他网络管理方式需运维预先配置。
- 区域内所有宿主机均可直接使用该区域 IP 池的公网地址和网关。
- 云镜像支持 cloud-init NoCloud、virtio 磁盘和 virtio 网卡。第一期只支持 Linux。
- Agent 以 root 运行，用于 system libvirt；不要运行在非受信宿主机。

## 构建

要求 Go 1.24+：

```bash
go test ./...
go vet ./...
make build
# 产物：./starloft-server-agent（Linux amd64，无 CGO）
```

## 镜像 GitHub Release 分发

1. 将 qcow2 母镜像作为 GitHub Release Asset 上传。
2. 计算 SHA256：

   ```bash
   sha256sum ubuntu-24.04.qcow2
   ```

3. 复制 `images.example.json` 为 `images.json`，替换 URL 和真实哈希。URL 必须为 `https://github.com/...`。
4. 安装时所有镜像拉取到 `config.image_dir`。主控 `create.image_path` 只传文件名，例如 `ubuntu-24.04.qcow2`，不传 URL、绝对路径或其他目录。
5. 私库可通过环境变量传入 `GITHUB_TOKEN`，不要把 Token 写进配置或清单。
6. 更新镜像后仅影响新实例；已有差分盘不应改变 backing file。建议不同版本使用不同文件名。

母镜像制作建议：使用发行版官方 GenericCloud qcow2；通过 `virt-customize` 等可信流程安装必要组件，完成清理后关机；检查镜像内 cloud-init、SSH 和 DHCP 不会覆盖 NoCloud 的固定网络。不要把母镜像直接用于实例写入。

## 安装

```bash
cp config.example.json config.json
cp images.example.json images.json
# 编辑 config.json 和 images.json，生产必须使用 wss://。
chmod +x scripts/*.sh
sudo ./scripts/install.sh ./config.json ./starloft-server-agent ./images.json
```

安装器安装依赖、镜像、配置、二进制和 systemd 服务，并保证网桥就绪；**不配置 NAT**。Ubuntu/netplan 宿主机上若 `config.bridge` 不存在，安装器会自动创建网桥并迁移宿主机公网 IP（见下节）；其他发行版或网络管理方式仍需运维预先配置网桥。

### 公网网桥（Ubuntu / netplan 自动创建）

`config.bridge` 不存在时，`install.sh` 在镜像下载完成后调用 `scripts/setup-bridge.py`：

- 自动探测唯一 IPv4 默认路由所在的上联网卡、该网卡上唯一的全局 IPv4（必须等于 `config.public_ip`）、网关、当前 DNS 和 MAC。只迁移 IPv4 与默认路由。
- 写入 `/etc/netplan/99-starloft-bridge.yaml`：宿主机 IPv4、默认路由、DNS 迁移到网桥，原网卡作为桥端口；网桥沿用原网卡 MAC；不启用 STP。
- 应用前执行 `netplan generate` 检查，应用后检查网桥地址、桥端口和默认路由。
- 应用前安排 systemd 定时器：默认 **600 秒**内未执行 `--confirm` 就自动恢复原配置；生成、应用或校验任一步失败会立即回滚。
- 自动创建目前只支持 netplan（Ubuntu 22.04/24.04）。Debian 12、Rocky/AlmaLinux 9 等其它网络管理方式仍需运维预先配置网桥。

环境变量：`STARLOFT_SETUP_BRIDGE=0` 关闭自动创建（网桥必须已存在）；`STARLOFT_BRIDGE_WATCHDOG=秒` 调整自动回滚时间（默认 600，0 关闭自动回滚）。

也可以先用 `--dry-run` 查看识别结果和将写入的配置：

```bash
sudo python3 scripts/setup-bridge.py --config config.json --dry-run
sudo python3 scripts/setup-bridge.py --config config.json
# 另开 SSH 确认可登录后执行（路径中的时间目录见脚本输出）
sudo python3 /var/lib/starloft-server/network-backup/<时间>/rollback.py --confirm
# 或立即回滚（不确认则等待自动回滚）
sudo python3 /var/lib/starloft-server/network-backup/<时间>/rollback.py --rollback /var/lib/starloft-server/network-backup/<时间>
```

上联网卡不是唯一默认路由、网卡上有多个 IPv4、存在全局 IPv6 地址或额外非默认 IPv4 路由、`public_ip` 不在上联网卡上时会拒绝执行，以免丢失现有配置；可显式指定 `--uplink`、`--address IP/前缀`、`--gateway`、`--dns`，确认覆盖已有地址、路由或非本脚本生成的 netplan 文件时加 `--force`。原 netplan 文件、脚本副本与状态保存在 `/var/lib/starloft-server/network-backup/`；安装结束时若配置仍待确认，会再次打印确认命令。

配置项：

| 字段 | 说明 |
|---|---|
| `master_url` | 完整主控 WebSocket 地址，不含 token |
| `host_code` | 后台宿主机唯一编码 |
| `agent_token` | 后台生成密钥 |
| `public_ip` | 宿主机独立公网 IPv4，仅标识与冲突校验 |
| `bridge` | 公网网桥名，默认 `br-public`；Ubuntu 上不存在时会自动创建 |
| `disk_dir` | 实例系统盘、cloud-init 目录 |
| `image_dir` | GitHub 下载的只读母镜像目录 |
| `state_dir` | 实例元数据、指令回执 |
| `max_instances` | 最大实例数，主控也应执行容量限制 |
| `heartbeat_seconds` | 5–300，建议 15 |
| `create_concurrency` | 1–8，默认 1 |
| `stop_timeout_seconds` | ACPI 正常关机等待时限 |

配置和实例元数据含敏感信息，权限均为 0600。日志不打印 Token 或实例密码。卸载 `sudo ./scripts/uninstall.sh` 不删除实例或母镜像。

## 主控协议

入口：

```text
GET /api/v1/server/agent/ws?host_code=kvm-cn-sh-01
Authorization: Bearer <agent_token>
```

一帧一个 JSON。Agent 上线发送：

```json
{"type":"hello","payload":{"agent_version":"1.0.0","hostname":"kvm-01","public_ip":"192.0.2.10","cpu_cores":32,"mem_mb":0,"disk_gb":0,"max_instances":50,"hypervisor":"KVM/QEMU (libvirt/virsh)"}}
```

`mem_mb` 待主控对接时可从 Agent 心跳补充；目前心跳包含实际 `mem_used_mb`、`disk_used_gb`、`cpu_usage` 和实例列表。

主控建机指令：

```json
{
  "type": "command",
  "payload": {
    "cmd_id": "cmd-unique-001",
    "action": "create",
    "instance": "srv202612050001",
    "params": {
      "hostname": "example-vm",
      "vcpu": 2,
      "mem_mb": 2048,
      "disk_gb": 40,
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

`instance` 是 libvirt domain 名：以小写字母开头，仅小写字母、数字、连字符，最长 48 字符。`bridge` 可以省略，Agent 使用本机配置；若传入则必须匹配。建机默认 `arping -D` 在公网网桥检测 IP 冲突；机房禁止此检测时，主控需显式传 `skip_ip_check=true`，此时必须由交换机/IPAM 防重复分配。

回执：

```json
{"type":"cmd_result","payload":{"cmd_id":"cmd-unique-001","action":"create","ok":true,"data":{"instance_no":"srv202612050001","state":"running","public_ip":"203.0.113.20","mac_address":"52:54:00:12:34:56"}}}
```

其他指令均使用同一信封，参数为空对象 `{}`。`sync` 返回本 Agent 管理的全部实例；不枚举或操作宿主机上的其他 libvirt VM。`reinstall` 使用本机保存的原始镜像、规格和网络参数重建，是**不可恢复的数据清空操作**，主控需二次确认。

## 运维

```bash
systemctl status starloft-server-agent
journalctl -u starloft-server-agent -f
/usr/local/bin/starloft-server-agent -config /etc/starloft-server-agent/config.json -check
sudo ./scripts/fetch-images.sh
```

## 当前边界

- 需要主控按新 endpoint 实现服务；不能直接使用现有 `/api/v1/agent/ws` 的 CD Host 模型。
- 不保证 cloud-init 完成 SSH 启动；`create` 成功表示 VM 已创建并启动。主控后续可增加 guest-agent 在线探测。
- 未实现动态 CPU/内存调整、数据盘、带宽限速、VNC、快照、迁移、Windows 和直接重置密码。
- 删除/reinstall 会物理清理对应实例目录；IP 是否重新可售由主控在收到成功回执后决定。
- 已在本机通过 Go 单测、vet 和 Linux amd64 编译。仍需在真实 KVM 宿主机、目标网段和 GitHub 镜像上执行集成验收。
