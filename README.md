# openwrt-ksu

面向 **KernelSU / SukiSU** 的无侵入容器化 **OpenWrt 25.12.7 + Aurora 1.4.0 + 原生 QMI 5G-A 基带仪表盘**模块。

在原厂 Android / HyperOS 系统中运行零挂载泄漏（`CLONE_NEWNS | CLONE_NEWUTS` + `MS_SLAVE`）的 OpenWrt LuCI 后台，无需修改 `/system`、不破坏 AVB2/Bootloader 回锁三绿，并通过零依赖纯 Go 的 Linux **`AF_QIPCRTR (42)`** 协议栈直连高通基带实现 5G-A 载波聚合监测、双卡锁频段、锁小区、短信/流量/热点管理与多核加速。

> 已在 **Xiaomi MIX Flip 2 (`bixi` / SM8750 / Snapdragon X80 / HyperOS 4 Android 17)** 真机完整验收，同时适用于支持 `AF_QIPCRTR` 的高通骁龙 KernelSU / SukiSU 设备。

---

## 核心特性

- **零泄漏容器隔离**：不触碰 `/system`，所有运行时位于 `/data/adb/bixi_openwrt/`，独立挂载命名空间 + 私有 `pivot_root` 净化 `/proc/mounts`（平滑回退 `chroot`），防止向宿主机全局挂载树泄漏；内置 `ip-full`、`conntrack`、`crond`（支持计划任务）与只读安全 `logread`（绝不干扰宿主机 `/dev/log` 与 `/proc/kmsg`）。
- **反墓碑冻结 & 高并发**：守护进程、容器与初始化流程主动迁出管理器 App 冻结组（`0::/` 根 cgroup + `oom_score_adj=-500`），`uhttpd` 并发 `-n 16`，带 `flock` 单实例防竞态与指数退避自愈，后台静置不断连、随时秒开 `http://127.0.0.1:8080`。
- **原生高通 `AF_QIPCRTR` QMI 全栈协议**（零 CGO、零外部依赖，与原厂 `qcrild` 共存不冲突）：
  - **5G-A / 载波聚合实时监测**：直读 QMI NAS `0x0024` / `0x004D` / `0x0031` / `0x00D2` / `0x0148` / `0x00AC` / `0x004F` / `0x0043`，严格按 3GPP 标准区分 `5G-A`（纯 SA 多载波 NR-CA 或 SA `NR_ADVANCED`）、`5G SA`、`5G NSA`、`4G+`、`4G`，完整展示 PCC/SCC 各载波频段/ARFCN/精确带宽/PCI 与同频/异频邻区。
  - **双卡锁频段 & 锁小区**：支持网络模式（自动 / 仅 4G / 5G SA / 仅 5G SA / 5G NSA）、EN-DC、LTE/NR 频段勾选锁定（持久化防 `qcrild` 覆盖 + 开机自动重放）、NR/LTE 小区锁定查看/手动输入（含频段与 SCS 选择及 `EARFCN=0`）/邻区一键锁定与一键解锁。
  - **双卡短信、SIM 卡、原生 eSIM (eUICC) 与 APN 真管理**：QMI WMS (`0x05`) 3GPP GSM-7/UCS-2/UDH 多段直发短信 + 真实 `mmssms.db` 智能选库与严格双卡隔离 + `content delete` 真删；QMI UIM (`0x0B`) 双卡 PIN/PUK/单卡断电上电；静态 ARM64 `bixi-lpac`（`AF_QIPCRTR` `qmi_qrtr` 逻辑通道 1–19 + `http/stdio` + 内嵌 GSMA/中国/Entrust CA）支持实体/外置 eUICC 卡读卡、切卡、重命名、删除、激活码下载预览与通知处理；QMI DMS (`0x002E`) 不断热点软复位基带；真切换默认数据卡、数据漫游与双卡 APN 增删改切。
- **Android 真热点、流量、TTL、CPU 与多核网络加速**：
  - 读取 `WifiConfigStoreSoftAp.xml` 真热点配置、下发 `cmd wifi start-softap`、通过 `dumpsys` 与单播 mDNS PTR 反查 iPhone 等设备主机名、支持 `iw station del` 真踢人与纯 Go 生成的扫码连 Wi-Fi 二维码；
  - 实时网速跟随当前默认出口（Wi-Fi / 蜂窝无缝切换），流量账本动态追踪双卡活跃 `rmnet_dataN`，聚合读取电池功率避免双电芯翻倍；
  - IPv6 NDP 豁免型 TTL (`iptables`/`ip6tables mangle`，自动联动暂停系统热点硬件卸载)、TCP BBR/Cubic、`rmnet_data*`/`wlan*`/`swlan*` RPS/XPS 分流、动态 `nft flowtable` 探测、Surfing `mihomo`/`clash`/`sing-box` 巡检自动超大核（CPU6/7）绑定，以及 CPU 真实频率基线、核心开关持久化与真实温区监控。
- **超低待机功耗 & 开箱即用**：关闭页面自动停轮询、后台无转发/无热点时自适应降频至 30s 巡检（整套后台待机功耗可忽略）；内置验真版 Aurora 1.4.0 主题与简体中文语言包；升级刷包自动走 `--offline` 离线刷新并清理旧废弃文件；支持 SukiSU / KernelSU 模块页 `updateJson` 一键检测更新。

---

## 安装与使用

### 方式一：首次安装（推荐）
1. 从 [Releases](https://github.com/Akenari011/openwrt-ksu/releases) 下载最新 `openwrt-ksu-v*.zip`。
2. 在 **SukiSU / KernelSU 管理器 → 模块 → 从本地安装** 刷入并重启。
3. 在模块列表点击 **「打开 / WebUI」**，点击 **「一键初始化 / 就地更新」**（独立后台会话约 1 分钟自动拉取 OpenWrt 25.12.7 rootfs 与全部 LuCI 组件）。
4. 完成后直接访问 `http://127.0.0.1:8080`（开启热点后也可通过热点网关 `:8080` 访问；建议到「系统 → 管理权」设置 root 密码）。

### 方式二：已有安装免重启热更新
保留已安装的软件包与全部配置，离线刷新宿主机二进制（含 `bixi-owrtd` 与 `bixi-lpac`）、内置 APK 与容器叠加层并自动重启守护进程：

```sh
B=/data/adb/bixi_openwrt M=/data/adb/modules/bixi_openwrt BB=/data/adb/ksu/bin/busybox; \
"$B/bin/bixi-owrtd" exec -- /usr/bin/curl -fL --retry 3 -o /run/bixi-owrt/update.zip \
  "https://github.com/Akenari011/openwrt-ksu/releases/latest/download/openwrt-ksu-v1.0.0-r9.zip" && \
("$B/bin/bixi-owrtd" stop || true) && \
"$BB" unzip -o "$B/run/update.zip" -d "$M" && \
rm -f "$B/bin/bixi-owrtd" "$B/bin/bixi-lpac" "$B/run/update.zip" && \
cp -f "$M/bin/bixi-owrtd" "$B/bin/bixi-owrtd" && \
cp -f "$M/bin/bixi-lpac" "$B/bin/bixi-lpac" && \
chmod 0755 "$B/bin/bixi-owrtd" "$M/bin/bixi-owrtd" "$B/bin/bixi-lpac" "$M/bin/bixi-lpac" && \
cp -f "$M/assets/overlay.tar.gz" "$B/assets/overlay.tar.gz" && \
rm -f "$B/assets/apks/"*.apk && cp -f "$M/assets/apks/"*.apk "$B/assets/apks/" && \
"$B/bin/bixi-owrtd" bootstrap --offline
```

### 常用调试命令
```sh
/data/adb/bixi_openwrt/bin/bixi-owrtd status      # 查看容器、端口与热点状态
/data/adb/bixi_openwrt/bin/bixi-owrtd qmi-probe   # 探测双卡 QMI 锁频/锁小区/5G-A 载波聚合与 cgroup
/data/adb/bixi_openwrt/bin/bixi-owrtd shell       # 进入 OpenWrt 容器 ash 终端
```

---

## 本地构建

依赖：Go 1.24+、Python 3、Node.js（用于前端 JS 语法检查）；若需重编 `bixi-lpac` 另需 `aarch64-linux-gnu-gcc` 与 `cmake`。

```bash
chmod +x build_module.sh scripts/build_bixi_lpac.sh
./build_module.sh
# 产物输出至 dist/openwrt-ksu-<version>.zip
```

---

## 来源与致谢

- **[dikeckaan/mu300-linux](https://github.com/dikeckaan/mu300-linux)**（[`minikano-openwrt-feats`](https://github.com/dikeckaan/mu300-linux/tree/minikano-openwrt-feats) 分支）：本项目网页看板与核心管理界面（`luci-app-mu300`）直接衍生自此项目，由衷感谢原作者 **[dikeckaan](https://github.com/dikeckaan)** 以及维护者 **[kanoqwq (minikano)](https://github.com/kanoqwq/mu300-linux)** 与社区贡献者在 OpenWrt 5G 看板、蜂窝锁定、短信、流量与设备管理方面的长期投入与开源分享。
- **[estkme-group/lpac](https://github.com/estkme-group/lpac)**：轻量级开源 C 语言 eUICC LPA 协议实现（v2.3.0）。
- **[OpenWrt](https://openwrt.org/)**：轻量级路由器发行版与 LuCI 框架。
- **[eamonxg/luci-theme-aurora](https://github.com/eamonxg/luci-theme-aurora)**：现代化 Aurora 主题与配置插件。
- **[btsearch/bunnylock](https://github.com/btsearch/bunnylock)** & **[Fronsipswu/qcom-band-menu](https://github.com/Fronsipswu/qcom-band-menu)**：高通 Android `AF_QIPCRTR` QMI 锁频段、锁小区与 5G-A 基带状态协议参考。

## 许可证

本项目遵循 MIT 许可证发布，并完整保留上游项目（`dikeckaan/mu300-linux`）及各内置开源组件的原始版权声明，详见 [LICENSE](LICENSE)。
