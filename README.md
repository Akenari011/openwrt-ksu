# openwrt-ksu

面向 **KernelSU / SukiSU** 的无侵入容器化 **OpenWrt 25.12.7 + Aurora 1.4.0 + 原生 QMI 5G-A 基带仪表盘**模块。

在原厂 Android / HyperOS 系统中运行零挂载泄漏（`CLONE_NEWNS | CLONE_NEWUTS` + `MS_SLAVE`）的 OpenWrt LuCI 后台，无需修改 `/system`、不破坏 AVB2 / Bootloader 回锁三绿，并通过零依赖纯 Go 的 Linux **`AF_QIPCRTR (42)`** 协议栈直连高通基带，提供 5G-A 载波聚合监测、双卡锁频段/锁小区、双卡短信与原生 eSIM、热点固定主机 IP 与多核网络加速。

> 已在 **Xiaomi MIX Flip 2 (`bixi` / SM8750 / Snapdragon X80 / HyperOS 4 Android 17)** 真机完整验收，并支持自适应扩展至其他高通骁龙 KernelSU / SukiSU 设备。

---

## 核心特性

- **零泄漏容器隔离**：不触碰 `/system`，所有运行时位于 `/data/adb/bixi_openwrt/`，独立挂载命名空间 + 私有 `pivot_root` 净化 `/proc/mounts`（平滑回退 `chroot`），防止向宿主机全局挂载树泄漏；内置 `ip-full`、`conntrack`、`crond`（支持计划任务）与只读安全 `logread`（绝不干扰宿主机 `/dev/log` 与 `/proc/kmsg`）。
- **反墓碑冻结 & 高并发**：守护进程、容器与初始化流程主动迁出管理器 App 冻结组（`0::/` 根 cgroup + `oom_score_adj=-500`），`uhttpd` 并发 `-n 16`，带 `flock` 单实例防竞态、指数退避自愈与日志轮转，后台静置不断连、随时秒开 `http://127.0.0.1:8080`。
- **原生高通 `AF_QIPCRTR` QMI 全栈协议**（零 CGO、零外部依赖，与原厂 `qcrild` 共存不冲突）：
  - **5G-A / 载波聚合实时监测**：直读 QMI NAS `0x0024` / `0x004D` / `0x0031` / `0x00D2` / `0x0148` / `0x00AC` / `0x004F` / `0x0043`，严格按 3GPP 标准区分 `5G-A`（纯 SA 多载波 NR-CA 或 SA `NR_ADVANCED`）、`5G SA`、`5G NSA`、`4G+`、`4G`，完整展示 PCC/SCC 各载波频段/ARFCN/精确带宽/PCI 与同频/异频邻区。
  - **双卡锁频段 & 锁小区**：支持网络模式（自动 / 仅 4G / 5G SA / 仅 5G SA / 5G NSA）、EN-DC、LTE/NR 频段勾选锁定（持久化防 `qcrild` 覆盖 + 开机自动重放）、NR/LTE 小区锁定查看/手动输入（含频段与 SCS 选择及 `EARFCN=0`）/邻区一键锁定与一键解锁。
  - **双卡短信、SIM 卡、原生 eSIM (eUICC) 与 APN 真管理**：QMI WMS (`0x05`) 3GPP GSM-7/UCS-2/UDH 多段直发短信 + 真实 `mmssms.db` 智能选库与严格双卡隔离 + `content delete` 真删 + 共享/分卡（`per_sim`）短信转发；QMI UIM (`0x0B`) 双卡 PIN/PUK/单卡断电上电；静态 ARM64 `bixi-lpac`（`AF_QIPCRTR` `qmi_qrtr` 逻辑通道 1–19 + `http/stdio` + 内嵌 GSMA/中国/Entrust CA）支持实体/外置 eUICC 卡读卡、切卡、重命名、删除、激活码下载预览与通知处理；QMI DMS (`0x002E`) 不断热点软复位基带；真切换默认数据卡、数据漫游与双卡 APN 增删改切。
- **Android 真热点、固定主机 IP、流量、TTL、CPU 与跨核网络加速**：
  - **热点固定主机 IP（纯 Root 零侵入）**：通过 `epoll` 零待机唤醒 `AF_NETLINK` 监听热点启停，1 秒内自动在热点口挂载固定 `/32` 别名（默认 `192.168.43.1`，支持预设与自定义 RFC1918 地址、冲突避让与离线自动撤除），不中断原厂 DHCP 与高通 IPA / BPF 硬件卸载，且与 `listen_lan` 解耦（既可供 LuCI 局域网访问，也可独立供 SSH/代理固定地址）；同步支持 Wi-Fi 7 (802.11be MLD) 状态识别。
  - 读取 `WifiConfigStoreSoftAp.xml` 真热点配置、下发 `cmd wifi start-softap`、通过 `dumpsys` 与单播 mDNS PTR 反查 iPhone 等设备主机名、支持 `iw station del` 真踢人与纯 Go 生成的扫码连 Wi-Fi 二维码。
  - 实时网速跟随当前默认出口（Wi-Fi / 蜂窝无缝切换），流量账本动态追踪双卡活跃 `rmnet_dataN`，聚合读取电池功率避免双电芯翻倍。
  - IPv6 NDP 豁免型 TTL (`iptables`/`ip6tables mangle`，自动联动暂停系统热点硬件卸载)、TCP BBR/Cubic、`rmnet_data*`/`wlan*`/`swlan*` 按实际 `cpufreq` 核心拓扑自适应计算 RPS/XPS 掩码、动态 `nft flowtable` 探测、Surfing `mihomo`/`clash`/`sing-box` 巡检自动绑定至本机大核/超大核，以及 CPU 真实频率基线、核心开关持久化与真实温区监控。
- **超低待机功耗 & 开箱即用**：关闭页面自动停轮询、后台无转发/无热点时自适应降频至 30s 巡检（Netlink 监听待机 0 唤醒）；内置验真版 Aurora 1.4.0 主题与简体中文语言包；升级刷包自动走 `--offline` 离线刷新并清理旧废弃文件；支持 SukiSU / KernelSU 模块页 `updateJson` 一键检测更新。

---

## 跨机型兼容性说明

| 设备类型 | OpenWrt 容器 / LuCI / 热点固定 IP / 流量 / TTL / CPU 加速 | 5G-A 监测 / 锁频段 / 锁小区 / 原生 eSIM (`AF_QIPCRTR`) | 短信 / 双卡 APN / 热点参数同步 |
| --- | --- | --- | --- |
| **高通骁龙旗舰/中端（SM8250–SM8850 等，ARM64 + Android 12–17 + KernelSU/SukiSU）** | 全功能支持（核心拓扑与机型名自动探测） | 全功能支持（直连高通 QMI NAS/DMS/UIM/WMS） | 全功能支持（部分 ROM 需保持 `cmd`/`dumpsys` 可用） |
| **联发科天玑 / 三星 Exynos / Google Tensor（ARM64 + KernelSU/SukiSU）** | 容器、LuCI、实时流量、热点固定 IP、TTL、CPU、计划任务可用 | 不可用（无高通 `AF_QIPCRTR` 基带节点，页面将安全降级提示） | 基础 Android 系统层功能可用，QMI 专有功能不生效 |

> 容器与宿主机架构要求：**ARM64 (`aarch64`)** + Linux 内核支持 `CLONE_NEWNS` / `CLONE_NEWUTS` 命名空间。

---

## 安装与使用

### 方式一：首次安装（推荐）
1. 从 [Releases](https://github.com/Akenari011/openwrt-ksu/releases) 下载最新 `openwrt-ksu-v*.zip`。
2. 在 **SukiSU / KernelSU 管理器 → 模块 → 从本地安装** 刷入并重启。
3. 在模块列表点击 **「打开 / WebUI」**，点击 **「一键初始化 / 就地更新」**（独立后台会话约 1 分钟自动拉取 OpenWrt 25.12.7 rootfs 与全部 LuCI 组件）。
4. 完成后直接访问 `http://127.0.0.1:8080`（开启热点并启用局域网访问后，也可固定通过 `http://192.168.43.1:8080` 或动态热点网关 `:8080` 访问；建议到「系统 → 管理权」设置 root 密码）。

### 方式二：已有安装免重启热更新
保留已安装的软件包与全部配置，自动读取 `update.json` 拉取最新 Release 包，离线刷新宿主机二进制（`bixi-owrtd` 与 `bixi-lpac`）、脚本权限、内置 APK 与容器叠加层并自动重启守护进程：

```sh
B=/data/adb/bixi_openwrt M=/data/adb/modules/bixi_openwrt BB=/data/adb/ksu/bin/busybox; \
URL=$("$B/bin/bixi-owrtd" exec -- /usr/bin/curl -fsSL "https://raw.githubusercontent.com/Akenari011/openwrt-ksu/main/update.json" | sed -n 's/.*"zipUrl"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'); \
[ -n "$URL" ] && \
"$B/bin/bixi-owrtd" exec -- /usr/bin/curl -fL --retry 3 -o /run/bixi-owrt/update.zip "$URL" && \
("$B/bin/bixi-owrtd" stop || true) && \
"$BB" unzip -o "$B/run/update.zip" -d "$M" && \
rm -f "$B/bin/bixi-owrtd" "$B/bin/bixi-lpac" "$B/run/update.zip" && \
cp -f "$M/bin/bixi-owrtd" "$B/bin/bixi-owrtd" && \
cp -f "$M/bin/bixi-lpac" "$B/bin/bixi-lpac" && \
chmod 0755 "$B/bin/bixi-owrtd" "$M/bin/bixi-owrtd" "$B/bin/bixi-lpac" "$M/bin/bixi-lpac" \
  "$M/customize.sh" "$M/service.sh" "$M/action.sh" "$M/uninstall.sh" && \
cp -f "$M/assets/overlay.tar.gz" "$B/assets/overlay.tar.gz" && \
rm -f "$B/assets/apks/"*.apk && cp -f "$M/assets/apks/"*.apk "$B/assets/apks/" && \
"$B/bin/bixi-owrtd" bootstrap --offline
```

### 常用调试命令
```sh
/data/adb/bixi_openwrt/bin/bixi-owrtd status                       # 查看容器、端口与热点状态
/data/adb/bixi_openwrt/bin/bixi-owrtd qmi-probe                    # 探测双卡 QMI 锁频/锁小区/5G-A 载波聚合与 cgroup
/data/adb/bixi_openwrt/bin/bixi-owrtd config-set --fixed-ip 192.168.43.1  # 设置或关闭(--fixed-ip off)热点固定 IP
/data/adb/bixi_openwrt/bin/bixi-owrtd shell                        # 进入 OpenWrt 容器 ash 终端
```

---

## 仓库目录结构

```text
├── build_module.sh              # 一键构建、全量静态/竞态门禁校验与 ZIP 打包脚本
├── cmd/bixi-owrtd/              # 宿主机纯 Go 静态 ARM64 守护进程（容器/QMI/桥接/eUICC/热点固定 IP）
├── module/                      # KernelSU/SukiSU 模块框架（module.prop、webroot、生命周期脚本）
├── overlay/
│   ├── luci-app-mu300/          # 上游 luci-app-mu300 网页看板与资源基线
│   └── bixi-overlay/            # Android KernelSU 容器适配层（ucode/rpcd/ACL/LuCI 视图覆写）
├── assets/
│   ├── apks/                    # 离线内置验真 OpenWrt APK（Aurora 主题及中文包）
│   └── bin/                     # 预编译静态 ARM64 bixi-lpac 及对应源码 SHA-256 校验清单
├── third_party/bixi-euicc/      # bixi-lpac 零依赖 qmi_qrtr APDU 驱动源码（GPL-3.0-or-later）与补丁
├── scripts/build_bixi_lpac.sh   # bixi-lpac 可复现静态 ARM64 交叉编译脚本
├── update.json                  # SukiSU/KernelSU 模块在线更新清单
└── CHANGELOG.md                 # 版本更新日志
```

---

## 本地构建

依赖：Go 1.24+、Python 3、Node.js 22+（用于全量 LuCI JS 与 WebUI 内联 JS 语法门禁）。

```bash
./build_module.sh
# 产物输出至 dist/openwrt-ksu-<version>.zip
```

若修改了 `third_party/bixi-euicc/` 下源码或需强制重新静态交叉编译 `assets/bin/bixi-lpac`（需安装 `aarch64-linux-gnu-gcc` 与 `cmake`）：

```bash
./build_module.sh --rebuild-lpac
# 或 REBUILD_LPAC=1 ./build_module.sh
```

---

## 来源与致谢

- **[dikeckaan/mu300-linux](https://github.com/dikeckaan/mu300-linux)**（[`minikano-openwrt-feats`](https://github.com/dikeckaan/mu300-linux/tree/minikano-openwrt-feats) 分支）：本项目网页看板与核心管理界面（`luci-app-mu300`）直接衍生自此项目，由衷感谢原作者 **[dikeckaan](https://github.com/dikeckaan)** 以及维护者 **[kanoqwq (minikano)](https://github.com/kanoqwq/mu300-linux)** 与社区贡献者在 OpenWrt 5G 看板、蜂窝锁定、短信、流量与设备管理方面的长期投入与开源分享。
- **[estkme-group/lpac](https://github.com/estkme-group/lpac)**：轻量级开源 C 语言 eUICC LPA 协议实现（v2.3.0）。
- **[OpenWrt](https://openwrt.org/)**：轻量级路由器发行版与 LuCI 框架。
- **[eamonxg/luci-theme-aurora](https://github.com/eamonxg/luci-theme-aurora)**：现代化 Aurora 主题与配置插件。
- **[btsearch/bunnylock](https://github.com/btsearch/bunnylock)** & **[Fronsipswu/qcom-band-menu](https://github.com/Fronsipswu/qcom-band-menu)**：高通 Android `AF_QIPCRTR` QMI 锁频段、锁小区与 5G-A 基带状态协议参考。

## 许可证

- 本项目主体代码（`cmd/bixi-owrtd/`、`module/`、`overlay/`、`scripts/`）遵循 **MIT 许可证** 发布，并完整保留上游项目（`dikeckaan/mu300-linux`）的原始版权声明，详见 [LICENSE](LICENSE)。
- 独立外置可执行文件 **`assets/bin/bixi-lpac`** 由以下第三方开源组件静态编译而成，独立作为子进程调用（通过标准输入输出与宿主机通信）：
  - **`estkme-group/lpac` v2.3.0**：核心库 `libeuicc` / `driver` 遵循 **LGPL-2.1**，CLI 入口遵循 **AGPL-3.0 / MIT**（详见上游仓库许可证）。
  - **`third_party/bixi-euicc/bixi-lpac-qmi-qrtr.c`**：零依赖 `AF_QIPCRTR` QMI UIM APDU 驱动，遵循 **GPL-3.0-or-later**；完整源码、补丁与可复现编译脚本 `scripts/build_bixi_lpac.sh` 均已随本仓库一并公开。
- 预打包于 `assets/apks/` 的 OpenWrt 主题包 **`luci-theme-aurora`** 遵循其上游原始许可证（Apache-2.0）。
