#!/usr/bin/env python3
"""在 netplan 宿主机上创建公网 Linux Bridge，并把宿主机 IPv4 迁移到网桥。

由 scripts/install.sh 在 config.bridge 不存在时调用，也可以单独执行。
只写 /etc/netplan/99-starloft-bridge.yaml；变更前备份到
/var/lib/starloft-server/network-backup/<时间>/，应用后默认 600 秒内未确认会自动回滚。
"""

from __future__ import annotations

import argparse
import contextlib
import ipaddress
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
from typing import Iterator, Optional

try:
    import fcntl
except ImportError:  # 仅 Linux 使用；保留导入以便在其它平台做静态检查
    fcntl = None  # type: ignore[assignment]

NETPLAN_DIR = Path("/etc/netplan")
NETPLAN_FILE = NETPLAN_DIR / "99-starloft-bridge.yaml"
BACKUP_ROOT = Path("/var/lib/starloft-server/network-backup")
PENDING_FILE = BACKUP_ROOT / "pending"
LOCK_FILE = Path("/run/lock/starloft-setup-bridge.lock")
DEFAULT_WATCHDOG = 600
VERIFY_TIMEOUT = 20.0
FALLBACK_DNS = ["223.5.5.5", "1.1.1.1"]
MARKER = "# Managed by StarLoft setup-bridge.py"
IFNAME_RE = re.compile(r"^[A-Za-z0-9_.-]{1,15}$")
MAC_RE = re.compile(r"^(?:[0-9a-f]{2}:){5}[0-9a-f]{2}$")


class SetupError(RuntimeError):
    pass


@dataclass
class Plan:
    bridge: str
    uplink: str
    address: str
    gateway: str
    dns: list[str]
    mac: Optional[str] = None


def info(message: str) -> None:
    print(message, flush=True)


def warn(message: str) -> None:
    print("提示: " + message, file=sys.stderr, flush=True)


def now_text() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def run(cmd: list[str], *, check: bool = False, timeout: float = 120.0) -> subprocess.CompletedProcess[str]:
    try:
        proc = subprocess.run(cmd, text=True, capture_output=True, timeout=timeout)
    except FileNotFoundError as exc:
        raise SetupError(f"缺少命令: {cmd[0]}") from exc
    except subprocess.TimeoutExpired as exc:
        raise SetupError(f"命令超时: {' '.join(cmd)}") from exc
    if check and proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or "").strip()
        raise SetupError(f"命令失败（退出码 {proc.returncode}）: {' '.join(cmd)}" + (f"\n{detail}" if detail else ""))
    return proc


def run_netplan(*args: str) -> str:
    proc = run(["netplan", *args], timeout=180.0)
    stdout = (proc.stdout or "").strip()
    stderr = (proc.stderr or "").strip()
    if proc.returncode != 0:
        raise SetupError(
            f"netplan {' '.join(args)} 失败（退出码 {proc.returncode}）" + (f"\n{stderr or stdout}" if (stderr or stdout) else "")
        )
    for text in (stdout, stderr):
        if text:
            print(text, flush=True)
    return stdout


def is_root() -> bool:
    return os.geteuid() == 0


def require_linux_root() -> None:
    if not sys.platform.startswith("linux"):
        raise SetupError("只支持 Linux")
    if not is_root():
        raise SetupError("请使用 root（sudo）执行")


def validate_ifname(name: str, label: str) -> str:
    if not IFNAME_RE.fullmatch(name):
        raise SetupError(f"{label} 名称无效: {name!r}（只允许字母、数字、点、下划线和连字符，最长 15 字符）")
    if name in (".", ".."):
        raise SetupError(f"{label} 名称无效: {name!r}")
    return name


@contextlib.contextmanager
def state_lock() -> Iterator[None]:
    if fcntl is None:
        yield
        return
    LOCK_FILE.parent.mkdir(parents=True, exist_ok=True)
    with open(LOCK_FILE, "a", encoding="utf-8") as handle:
        fcntl.flock(handle.fileno(), fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(handle.fileno(), fcntl.LOCK_UN)


def atomic_write(path: Path, data: bytes, mode: int) -> None:
    fd, tmp_name = tempfile.mkstemp(dir=str(path.parent), prefix=f".{path.name}.")
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp_name, path)
    except BaseException:
        with contextlib.suppress(OSError):
            os.close(fd)
        with contextlib.suppress(OSError):
            os.unlink(tmp_name)
        raise


def write_text_atomic(path: Path, text: str, mode: int = 0o600) -> None:
    atomic_write(path, text.encode("utf-8"), mode)


def ip_json(args: list[str], *, check: bool = True) -> list[dict]:
    proc = run(["ip", "-j", *args], check=False)
    if proc.returncode != 0:
        if check:
            detail = (proc.stderr or proc.stdout or "").strip()
            raise SetupError(f"ip {' '.join(args)} 失败" + (f": {detail}" if detail else ""))
        return []
    try:
        data = json.loads(proc.stdout or "[]")
    except json.JSONDecodeError as exc:
        raise SetupError(f"无法解析 ip -j 输出: {exc}") from exc
    if not isinstance(data, list):
        raise SetupError("ip -j 输出格式异常")
    return data


def read_link(name: str) -> Optional[dict]:
    proc = run(["ip", "-j", "link", "show", "dev", name], check=False)
    if proc.returncode != 0:
        return None
    try:
        data = json.loads(proc.stdout or "[]")
    except json.JSONDecodeError:
        return None
    return data[0] if data else None


def default_routes() -> list[dict]:
    return ip_json(["-4", "route", "show", "default"])


def detect_default_route() -> dict:
    routes = default_routes()
    if len(routes) != 1:
        raise SetupError(f"检测到 {len(routes)} 条 IPv4 默认路由，无法自动确定上联；请用 --uplink 与 --gateway 明确指定")
    route = routes[0]
    if not route.get("gateway") or not route.get("dev"):
        raise SetupError("默认路由缺少 gateway/dev（例如多跳路由），请用 --uplink 与 --gateway 明确指定")
    return route


def global_ipv4(uplink: str) -> list[tuple[str, int]]:
    result: list[tuple[str, int]] = []
    for link in ip_json(["-4", "addr", "show", "dev", uplink]):
        for addr in link.get("addr_info", []):
            if addr.get("family") != "inet":
                continue
            local = addr.get("local")
            if not local:
                continue
            # scope 缺省时按全局地址处理；只排除 loopback/link 等非公网作用域
            if addr.get("scope") not in (None, "global"):
                continue
            try:
                address = ipaddress.IPv4Address(local)
            except ValueError:
                continue
            if address.is_loopback:
                continue
            result.append((local, int(addr.get("prefixlen", 32))))
    return result


def detect_address(uplink: str, public_ip: Optional[str]) -> str:
    current = global_ipv4(uplink)
    if len(current) != 1:
        raise SetupError(
            f"上联网卡 {uplink} 上有 {len(current)} 个全局 IPv4 地址，无法自动迁移；"
            "请用 --address IP/前缀 指定，确认后用 --force 覆盖现有地址"
        )
    local, prefix = current[0]
    if public_ip and local != public_ip:
        raise SetupError(
            f"config.public_ip={public_ip} 不在上联网卡 {uplink} 上（当前是 {local}）；"
            "该网卡可能不是宿主机公网入口，请用 --uplink/--address/--gateway 明确指定"
        )
    return f"{local}/{prefix}"


def global_ipv6_addresses(uplink: str) -> list[str]:
    result: list[str] = []
    for link in ip_json(["-6", "addr", "show", "dev", uplink], check=False):
        for addr in link.get("addr_info", []):
            if addr.get("family") != "inet6" or addr.get("scope") != "global":
                continue
            local = addr.get("local")
            if local:
                result.append(str(local))
    return result


def extra_ipv4_routes(uplink: str) -> list[str]:
    result: list[str] = []
    for route in ip_json(["-4", "route", "show", "dev", uplink], check=False):
        if route.get("dst") == "default" or route.get("protocol") == "kernel":
            continue
        result.append(str(route.get("dst") or "link"))
    return result


def _parse_dns_text(text: str) -> list[str]:
    found: list[str] = []
    for token in re.split(r"[\s,]+", text.strip()):
        token = token.strip().strip("[]")
        if not token:
            continue
        try:
            address = ipaddress.ip_address(token)
        except ValueError:
            continue
        if address.is_loopback:
            continue
        value = str(address)
        if value not in found:
            found.append(value)
    return found


def detect_dns(uplink: str) -> list[str]:
    found: list[str] = []
    if shutil.which("resolvectl"):
        proc = run(["resolvectl", "dns", uplink], check=False, timeout=15.0)
        if proc.returncode == 0:
            found = _parse_dns_text(proc.stdout or "")
    if not found:
        try:
            text = Path("/etc/resolv.conf").read_text(encoding="utf-8", errors="ignore")
        except OSError:
            text = ""
        for line in text.splitlines():
            fields = line.split()
            if len(fields) >= 2 and fields[0] == "nameserver":
                found.extend(_parse_dns_text(fields[1]))
    deduped: list[str] = []
    for value in found:
        if value not in deduped:
            deduped.append(value)
    if deduped:
        return deduped
    warn("未能从当前网络检测到 DNS，将使用 " + "、".join(FALLBACK_DNS) + "（可用 --dns 覆盖）")
    return list(FALLBACK_DNS)


def parse_dns_option(text: str) -> list[str]:
    dns: list[str] = []
    for token in re.split(r"[\s,]+", text.strip()):
        if not token:
            continue
        try:
            address = ipaddress.ip_address(token)
        except ValueError as exc:
            raise SetupError(f"--dns 中的 {token!r} 不是合法 IP 地址") from exc
        if address.is_loopback:
            raise SetupError(f"--dns 不能使用回环地址: {token}")
        value = str(address)
        if value not in dns:
            dns.append(value)
    if not dns:
        raise SetupError("--dns 至少需要一个地址")
    return dns


def read_mac(uplink: str) -> Optional[str]:
    try:
        value = Path(f"/sys/class/net/{uplink}/address").read_text(encoding="ascii").strip().lower()
    except OSError:
        return None
    if value == "00:00:00:00:00:00" or not MAC_RE.fullmatch(value):
        return None
    return value


def render_netplan(plan: Plan) -> str:
    lines = [
        MARKER + "（由 scripts/setup-bridge.py 生成，请勿手工修改）",
        "network:",
        "  version: 2",
        "  ethernets:",
        f"    {plan.uplink}:",
        "      dhcp4: false",
        "      addresses: []",
        "      routes: []",
        "      nameservers:",
        "        addresses: []",
        "  bridges:",
        f"    {plan.bridge}:",
        "      interfaces:",
        f"        - {plan.uplink}",
        "      addresses:",
        f"        - {plan.address}",
        "      routes:",
        "        - to: default",
        f"          via: {plan.gateway}",
        "      nameservers:",
        "        addresses:",
    ]
    for server in plan.dns:
        lines.append(f"          - {server}")
    lines.extend(
        [
            "      parameters:",
            "        stp: false",
            "        forward-delay: 0",
        ]
    )
    if plan.mac:
        lines.append(f'      macaddress: "{plan.mac}"')
    return "\n".join(lines) + "\n"


def read_config(path: Optional[str]) -> dict:
    if not path:
        return {}
    try:
        raw = Path(path).read_text(encoding="utf-8")
    except OSError as exc:
        raise SetupError(f"读取配置失败 {path}: {exc}") from exc
    try:
        data = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise SetupError(f"解析配置失败 {path}: {exc}") from exc
    if not isinstance(data, dict):
        raise SetupError(f"配置文件不是 JSON 对象: {path}")
    return data


def resolve_bridge_name(args: argparse.Namespace, cfg: dict) -> str:
    name = args.bridge or cfg.get("bridge") or "br-public"
    if not isinstance(name, str):
        raise SetupError("bridge 必须是字符串")
    return validate_ifname(name, "网桥")


def validate_gateway(value: str) -> str:
    try:
        address = ipaddress.IPv4Address(value)
    except ValueError as exc:
        raise SetupError(f"网关不是合法 IPv4 地址: {value}") from exc
    if address.is_unspecified or address.is_multicast or address.is_reserved or address == ipaddress.IPv4Address("255.255.255.255"):
        raise SetupError(f"网关不是可用的单播地址: {value}")
    return str(address)


def build_plan(args: argparse.Namespace, cfg: dict, bridge: str) -> tuple[Plan, list[str]]:
    notes: list[str] = []
    route: Optional[dict] = None
    need_route = not (args.uplink and args.gateway)
    if need_route:
        route = detect_default_route()
    uplink = args.uplink or (route or {}).get("dev")
    gateway = args.gateway
    if not gateway and route and uplink == route.get("dev"):
        gateway = route.get("gateway")
    if not uplink:
        raise SetupError("无法确定上联网卡，请用 --uplink 指定")
    if not gateway:
        raise SetupError("无法确定网关，请用 --gateway 指定")
    uplink = validate_ifname(str(uplink), "上联网卡")
    if not Path(f"/sys/class/net/{uplink}").exists():
        raise SetupError(f"上联网卡 {uplink} 不存在")
    if Path(f"/sys/class/net/{uplink}/bridge").exists():
        raise SetupError(f"{uplink} 本身是 Linux Bridge，不能再作为桥端口")
    uplink_link = read_link(uplink)
    if uplink_link is None:
        raise SetupError(f"无法读取上联网卡 {uplink}")
    if uplink_link.get("master"):
        raise SetupError(f"上联网卡 {uplink} 已属于 {uplink_link.get('master')}，不会重复迁移")
    gateway = validate_gateway(str(gateway))

    public_ip = args.public_ip or cfg.get("public_ip")
    if public_ip is not None:
        try:
            public_ip = str(ipaddress.IPv4Address(str(public_ip)))
        except ValueError as exc:
            raise SetupError(f"public_ip 不是合法 IPv4 地址: {public_ip!r}") from exc

    current = global_ipv4(uplink)
    ipv6 = global_ipv6_addresses(uplink)
    if ipv6:
        if not args.force:
            raise SetupError(
                f"上联网卡 {uplink} 存在全局 IPv6 地址（{'、'.join(ipv6)}）；"
                "本脚本只迁移 IPv4 并会清空上联网卡的原地址配置。确认后加 --force"
            )
        notes.append(f"已按 --force 清空上联网卡原有 IPv6 地址（{'、'.join(ipv6)}）")
    extra_routes = extra_ipv4_routes(uplink)
    if extra_routes:
        if not args.force:
            raise SetupError(
                f"上联网卡 {uplink} 存在额外的非默认 IPv4 路由（{'、'.join(extra_routes)}）；"
                "自动迁移只迁移默认路由。确认后加 --force"
            )
        notes.append(f"已按 --force 忽略上联网卡的额外路由（{'、'.join(extra_routes)}）")
    if args.address:
        try:
            wanted = ipaddress.ip_interface(args.address)
        except ValueError as exc:
            raise SetupError(f"--address 不是合法的 IP/前缀: {args.address}") from exc
        if wanted.version != 4:
            raise SetupError("--address 只支持 IPv4")
    else:
        if not public_ip:
            raise SetupError("缺少 public_ip（--public-ip 或 config.public_ip），无法推断地址；也可用 --address 指定")
        wanted = ipaddress.ip_interface(detect_address(uplink, public_ip))
    address = f"{wanted.ip}/{wanted.network.prefixlen}"

    if wanted.network.prefixlen < 30 and ipaddress.IPv4Address(gateway) not in wanted.network:
        raise SetupError(f"网关 {gateway} 不在 {address} 所在网段 {wanted.network}")
    if wanted.ip == ipaddress.IPv4Address(gateway):
        raise SetupError("网关不能与宿主机地址相同")

    existing = {f"{local}/{prefix}" for local, prefix in current}
    if existing != {address}:
        if not args.force:
            have = "、".join(sorted(existing)) if existing else "无"
            raise SetupError(
                f"上联网卡 {uplink} 当前 IPv4 为 {have}，与将迁移的 {address} 不一致；"
                "迁移会清空该网卡其它 IPv4 配置。确认后加 --force"
            )
        notes.append(f"已按 --force 覆盖上联网卡原有地址配置（原地址: {'、'.join(sorted(existing)) or '无'}）")

    if args.dns is not None:
        dns = parse_dns_option(args.dns)
    else:
        dns = detect_dns(uplink)
    mac = read_mac(uplink)
    return Plan(bridge=bridge, uplink=uplink, address=address, gateway=gateway, dns=dns, mac=mac), notes


def netplan_available() -> bool:
    return shutil.which("netplan") is not None and NETPLAN_DIR.is_dir() and any(NETPLAN_DIR.glob("*.yaml"))


def read_meta(backup_dir: Path) -> dict[str, str]:
    meta: dict[str, str] = {}
    try:
        text = (backup_dir / "meta").read_text(encoding="utf-8")
    except OSError as exc:
        raise SetupError(f"读取备份元数据失败 {backup_dir / 'meta'}: {exc}") from exc
    for line in text.splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            meta[key] = value
    return meta


def write_meta(backup_dir: Path, meta: dict[str, str]) -> None:
    text = "".join(f"{key}={value}\n" for key, value in meta.items())
    write_text_atomic(backup_dir / "meta", text)


def new_backup_dir() -> Path:
    BACKUP_ROOT.mkdir(parents=True, exist_ok=True, mode=0o700)
    with contextlib.suppress(OSError):
        os.chmod(BACKUP_ROOT, 0o700)
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    for index in range(100):
        name = stamp if index == 0 else f"{stamp}-{index}"
        candidate = BACKUP_ROOT / name
        try:
            candidate.mkdir(mode=0o700)
            return candidate
        except FileExistsError:
            continue
    raise SetupError("无法在备份目录中创建唯一子目录")


def resolve_backup_dir(value: str) -> Path:
    if value:
        candidate = Path(value)
    else:
        if not PENDING_FILE.exists():
            raise SetupError("没有待回滚的网桥配置")
        try:
            candidate = Path(PENDING_FILE.read_text(encoding="utf-8").strip())
        except OSError as exc:
            raise SetupError(f"读取待确认状态失败: {exc}") from exc
    resolved = candidate.resolve()
    root = BACKUP_ROOT.resolve()
    if resolved != root and root not in resolved.parents:
        raise SetupError(f"备份目录不在 {BACKUP_ROOT} 下，拒绝操作: {resolved}")
    if not (resolved / "meta").is_file():
        raise SetupError(f"备份目录不完整: {resolved}")
    return resolved


def clear_pending(backup_dir: Path) -> None:
    with contextlib.suppress(OSError):
        if not PENDING_FILE.exists():
            return
        pending = Path(PENDING_FILE.read_text(encoding="utf-8").strip()).resolve()
        if pending == backup_dir.resolve():
            PENDING_FILE.unlink()


def stop_timer(unit: str) -> None:
    if unit:
        run(["systemctl", "stop", f"{unit}.timer"], check=False, timeout=30.0)


def timer_active(unit: str) -> bool:
    if not unit:
        return False
    proc = run(["systemctl", "is-active", "--quiet", f"{unit}.timer"], check=False, timeout=15.0)
    return proc.returncode == 0


def service_active(unit: str) -> bool:
    if not unit:
        return False
    proc = run(["systemctl", "is-active", "--quiet", f"{unit}.service"], check=False, timeout=15.0)
    return proc.returncode == 0


def bridge_has_address(bridge: str, address: str) -> bool:
    try:
        wanted = ipaddress.ip_interface(address)
    except ValueError:
        return False
    try:
        links = ip_json(["-4", "addr", "show", "dev", bridge], check=False)
    except SetupError:
        return False
    for link in links:
        for addr in link.get("addr_info", []):
            if addr.get("family") == "inet" and addr.get("local") == str(wanted.ip) and int(addr.get("prefixlen", 0)) == wanted.network.prefixlen:
                return True
    return False


def verify_once(plan: Plan) -> Optional[str]:
    if not Path(f"/sys/class/net/{plan.bridge}/bridge").is_dir():
        return f"网桥 {plan.bridge} 尚未出现"
    link = read_link(plan.uplink)
    if link is None:
        return f"上联网卡 {plan.uplink} 不存在"
    if link.get("master") != plan.bridge:
        return f"上联网卡 {plan.uplink} 未加入网桥 {plan.bridge}"
    if not bridge_has_address(plan.bridge, plan.address):
        return f"网桥 {plan.bridge} 没有地址 {plan.address}"
    routes = default_routes()
    if not any(route.get("gateway") == plan.gateway and route.get("dev") == plan.bridge for route in routes):
        return f"默认路由不是经由 {plan.gateway} dev {plan.bridge}"
    if any(route.get("dev") == plan.uplink for route in routes):
        return f"上联网卡 {plan.uplink} 仍保留默认路由"
    return None


def wait_verified(plan: Plan, timeout: float = VERIFY_TIMEOUT) -> Optional[str]:
    deadline = time.monotonic() + timeout
    reason = "未检查"
    while True:
        reason = verify_once(plan) or ""
        if not reason:
            return None
        if time.monotonic() >= deadline:
            return reason
        time.sleep(0.5)


def do_rollback(backup_dir: Path) -> int:
    meta = read_meta(backup_dir)
    unit = meta.get("TIMER_UNIT", "")
    stop_timer(unit)
    if meta.get("HAD_TARGET") == "1":
        try:
            data = (backup_dir / "target.yaml").read_bytes()
        except OSError as exc:
            raise SetupError(f"读取原 netplan 备份失败: {exc}") from exc
        mode = int(meta.get("TARGET_MODE", "600") or "600")
        atomic_write(NETPLAN_FILE, data, mode)
    else:
        with contextlib.suppress(FileNotFoundError):
            NETPLAN_FILE.unlink()
    run_netplan("generate")
    run_netplan("apply")
    clear_pending(backup_dir)
    with contextlib.suppress(OSError):
        (backup_dir / "STATE").write_text("ROLLED_BACK " + now_text() + "\n", encoding="utf-8")
    info(f"已恢复原网络配置（备份 {backup_dir}），不再使用自动创建的网桥")
    return 0


def cmd_rollback(value: str) -> int:
    require_linux_root()
    with state_lock():
        backup_dir = resolve_backup_dir(value)
        return do_rollback(backup_dir)


def cmd_confirm() -> int:
    require_linux_root()
    with state_lock():
        if not PENDING_FILE.exists():
            info("没有待确认的网桥配置")
            return 0
        try:
            backup_dir = resolve_backup_dir("")
        except SetupError:
            PENDING_FILE.unlink(missing_ok=True)
            raise
        meta = read_meta(backup_dir)
        unit = meta.get("TIMER_UNIT", "")
        bridge = meta.get("BRIDGE", "")
        address = meta.get("ADDRESS", "")
        if service_active(unit):
            raise SetupError("自动回滚已经开始，无法确认；请等待回滚完成后重新安装")
        if not Path(f"/sys/class/net/{bridge}/bridge").is_dir() or not bridge_has_address(bridge, address):
            raise SetupError(f"网桥 {bridge} 当前不存在或没有地址 {address}，配置可能已回滚，未确认")
        if unit:
            stop_timer(unit)
            if timer_active(unit):
                raise SetupError(f"无法取消自动回滚定时器 {unit}.timer，请手工检查 systemctl status {unit}.timer")
            if service_active(unit):
                raise SetupError("自动回滚已经开始，无法确认；请等待回滚完成后重新安装")
        PENDING_FILE.unlink(missing_ok=True)
        with contextlib.suppress(OSError):
            (backup_dir / "STATE").write_text("CONFIRMED " + now_text() + "\n", encoding="utf-8")
        info(f"已确认网桥 {bridge} 配置，自动回滚已取消；备份保留在 {backup_dir}")
        return 0


def cmd_apply(args: argparse.Namespace) -> int:
    if not sys.platform.startswith("linux"):
        raise SetupError("只支持 Linux")
    if not args.dry_run:
        require_linux_root()
    cfg = read_config(args.config)
    bridge = resolve_bridge_name(args, cfg)

    if PENDING_FILE.exists():
        try:
            pending = PENDING_FILE.read_text(encoding="utf-8").strip()
        except OSError:
            pending = ""
        raise SetupError(
            "存在待确认的网桥配置变更"
            + (f"（{pending}）" if pending else "")
            + "；请先验证 SSH 后执行 --confirm，或执行 --rollback / 等待自动回滚，再重新运行"
        )
    if Path(f"/sys/class/net/{bridge}").exists():
        if Path(f"/sys/class/net/{bridge}/bridge").is_dir():
            info(f"网桥 {bridge} 已存在，跳过创建")
            return 0
        raise SetupError(f"{bridge} 已存在但不是 Linux Bridge，拒绝修改")
    if not netplan_available():
        raise SetupError(
            "未发现可用的 netplan 配置（自动创建仅支持 Ubuntu/netplan 宿主机）；"
            "请按 README 手工配置公网网桥，或改用 Ubuntu 22.04/24.04"
        )
    if args.watchdog != 0 and not (30 <= args.watchdog <= 86400):
        raise SetupError("--watchdog 必须是 0（关闭）或 30-86400 秒")

    plan, notes = build_plan(args, cfg, bridge)
    for note in notes:
        warn(note)
    content = render_netplan(plan)

    if args.dry_run:
        info("目标网桥: " + plan.bridge)
        info("上联网卡: " + plan.uplink + (f"（MAC {plan.mac}）" if plan.mac else ""))
        info("宿主机地址: " + plan.address)
        info("网关: " + plan.gateway)
        info("DNS: " + "、".join(plan.dns))
        info("将写入: " + str(NETPLAN_FILE))
        print(content, end="")
        return 0

    if NETPLAN_FILE.exists():
        try:
            old_text = NETPLAN_FILE.read_text(encoding="utf-8", errors="ignore")
        except OSError as exc:
            raise SetupError(f"读取现有 {NETPLAN_FILE} 失败: {exc}") from exc
        if MARKER not in old_text and not args.force:
            raise SetupError(f"{NETPLAN_FILE} 已存在且不是本脚本生成的配置；为避免覆盖请先确认，必要时加 --force（会先备份）")

    backup_dir = new_backup_dir()
    os.chmod(backup_dir, 0o700)
    had_target = NETPLAN_FILE.exists()
    target_mode = 0o600
    if had_target:
        try:
            mode_bits = NETPLAN_FILE.stat().st_mode & 0o777
            target_mode = mode_bits or 0o600
            (backup_dir / "target.yaml").write_bytes(NETPLAN_FILE.read_bytes())
        except OSError as exc:
            raise SetupError(f"备份 {NETPLAN_FILE} 失败: {exc}") from exc
    meta: dict[str, str] = {
        "BRIDGE": plan.bridge,
        "UPLINK": plan.uplink,
        "ADDRESS": plan.address,
        "GATEWAY": plan.gateway,
        "HAD_TARGET": "1" if had_target else "0",
        "TARGET_MODE": format(target_mode, "o"),
        "TIMER_UNIT": "",
        "CREATED_AT": now_text(),
    }
    write_meta(backup_dir, meta)

    def fail_with_rollback(message: str) -> int:
        info("正在回滚网络配置……")
        try:
            do_rollback(backup_dir)
        except SetupError as rollback_error:
            print(
                f"错误: 回滚失败: {rollback_error}\n原始配置备份在 {backup_dir}；请从控制台手工恢复网络后重试",
                file=sys.stderr,
                flush=True,
            )
            return 1
        raise SetupError(message + "；已恢复原网络配置")

    rollback_script = backup_dir / "rollback.py"
    try:
        shutil.copyfile(Path(__file__).resolve(), rollback_script)
        os.chmod(rollback_script, 0o700)
    except OSError as exc:
        raise SetupError(f"准备回滚脚本失败: {exc}") from exc

    unit = ""
    if args.watchdog > 0:
        unit = f"starloft-bridge-rollback-{int(time.time())}"
        cmd = [
            "systemd-run",
            "--quiet",
            "--collect",
            f"--unit={unit}",
            f"--on-active={args.watchdog}s",
            "--",
            sys.executable,
            str(rollback_script),
            "--rollback",
            str(backup_dir),
        ]
        proc = run(cmd, check=False, timeout=30.0)
        if proc.returncode != 0:
            detail = (proc.stderr or proc.stdout or "").strip()
            raise SetupError("创建自动回滚定时器失败，未修改网络配置" + (f": {detail}" if detail else ""))
        meta["TIMER_UNIT"] = unit
        write_meta(backup_dir, meta)
        info(f"已安排自动回滚：{args.watchdog} 秒内未确认将恢复原网络配置（定时器 {unit}.timer）")
    else:
        info("已关闭自动回滚（--watchdog 0）；如网络异常需手工执行回滚")

    try:
        write_text_atomic(NETPLAN_FILE, content, 0o600)
        run_netplan("generate")
    except SetupError as exc:
        # generate 失败时网络尚未被改动，直接恢复文件并取消定时器
        try:
            if had_target:
                atomic_write(NETPLAN_FILE, (backup_dir / "target.yaml").read_bytes(), target_mode)
            else:
                NETPLAN_FILE.unlink(missing_ok=True)
        finally:
            stop_timer(unit)
            clear_pending(backup_dir)
        raise SetupError(str(exc) + "；未应用网络配置")

    write_text_atomic(PENDING_FILE, str(backup_dir) + "\n")
    try:
        run_netplan("apply")
    except SetupError as exc:
        return fail_with_rollback(str(exc))

    reason = wait_verified(plan)
    if reason:
        return fail_with_rollback("网桥应用后校验失败: " + reason)

    info("")
    info(f"网桥 {plan.bridge} 已创建并应用：")
    info(f"  上联网卡: {plan.uplink}" + (f"（MAC {plan.mac}，网桥沿用该 MAC）" if plan.mac else ""))
    info(f"  宿主机地址: {plan.address}")
    info(f"  网关: {plan.gateway}")
    info(f"  DNS: {'、'.join(plan.dns)}")
    info(f"  配置: {NETPLAN_FILE}")
    info(f"  备份: {backup_dir}")
    if args.watchdog > 0:
        info("")
        info("请立即新开一个 SSH 会话确认登录正常，确认后执行：")
        info(f"  sudo python3 {rollback_script} --confirm")
        info(f"若 {args.watchdog} 秒内未确认，将自动恢复原网络配置。")
    else:
        info("")
        info("请新开一个 SSH 会话确认登录正常，确认后执行：")
        info(f"  sudo python3 {rollback_script} --confirm")
        info(f"如网络异常，执行 sudo python3 {rollback_script} --rollback {backup_dir}")
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="在 netplan 宿主机上创建公网 Linux Bridge 并迁移宿主机 IPv4",
    )
    parser.add_argument("--config", help="config.json 路径，读取 bridge 与 public_ip")
    parser.add_argument("--bridge", help="网桥名；默认取 config.bridge，否则 br-public")
    parser.add_argument("--public-ip", dest="public_ip", help="宿主机公网 IPv4；默认取 config.public_ip")
    parser.add_argument("--uplink", help="上联网卡；默认取默认路由所在网卡")
    parser.add_argument("--address", help="网桥 IPv4/前缀，如 203.0.113.10/24；默认取上联网卡当前地址")
    parser.add_argument("--gateway", help="IPv4 网关；默认取当前默认路由")
    parser.add_argument("--dns", help="网桥 DNS，空格或逗号分隔；默认沿用当前 DNS")
    parser.add_argument("--dry-run", action="store_true", help="只打印探测结果和将生成的 netplan 配置，不写文件")
    parser.add_argument("--force", action="store_true", help="允许覆盖非本脚本生成的 netplan 文件或迁移多个/不同的 IPv4 地址")
    parser.add_argument("--watchdog", type=int, default=DEFAULT_WATCHDOG, help="未确认自动回滚秒数（默认 600，0 关闭）")
    parser.add_argument("--confirm", action="store_true", help="确认网桥配置并取消自动回滚")
    parser.add_argument("--rollback", nargs="?", const="", default=None, metavar="BACKUP_DIR", help="立即恢复原网络配置（默认使用待确认的备份）")
    return parser


def main(argv: Optional[list[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    if args.confirm and args.rollback is not None:
        parser.error("--confirm 与 --rollback 不能同时使用")
    try:
        if args.confirm:
            return cmd_confirm()
        if args.rollback is not None:
            return cmd_rollback(args.rollback)
        if args.dry_run:
            return cmd_apply(args)
        with state_lock():
            return cmd_apply(args)
    except SetupError as exc:
        print("错误: " + str(exc), file=sys.stderr, flush=True)
        return 1


if __name__ == "__main__":
    sys.exit(main())
