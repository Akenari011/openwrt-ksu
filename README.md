# openwrt-ksu

面向 **KernelSU / SukiSU** 的无侵入容器化 **OpenWrt 25.12.7 + Aurora 1.4.0 + 原生 QMI 5G-A 基带仪表盘**模块。

在原厂 Android / HyperOS 系统中运行零挂载泄漏（`CLONE_NEWNS | CLONE_NEWUTS` + `MS_SLAVE`）的 OpenWrt LuCI 后台，无需修改 `/system`、不破坏 AVB2/Bootloader 回锁三绿，并通过零依赖纯 Go 的 Linux **`AF_QIPCRTR (42)`** 协议栈直连高通基带实现 5G-A 载波聚合监测、双卡锁频段、锁小区、短信/流量/热点管理与多核加速。

> 已在 **Xiaomi MIX Flip 2 (`bixi` / SM8750 / Snapdragon X80 / HyperOS 4 Android 17)** 真机完整验收，同时适用于支持 `AF_QIPCRTR` 的高通骁龙 KernelSU / SukiSU 设备。

---

## 核心特性

- **零泄漏容器隔离**：不触碰 `/system`，所有运行时位于 `/data/adb/bixi_openwrt/`，独立挂载命名空间防止向宿主机全局挂载树泄漏。
- **反墓碑冻结 & 高并发**：守护进程与容器初始化主动迁出管理器 App 冻结组（`0::/` 根 cgroup + `oom_score_adj=-500`），`uhttpd` 并发 `-n 16`，后台静置不断连、随时秒开 `http://127.0.0.1:8080`。
- **原生高通 `AF_QIPCRTR` QMI 协议栈**（零 CGO、零外部依赖，与原厂 `qcrild` 共存不冲突）：
  - **5G-A / 载波聚合实时监测**：直读 QMI NAS `0x0024` / `0x004D` / `0x0031` / `0x00D2` / `0x0148` / `0x00AC` / `0x004F` / `0x0043`，完整展示 `5G-A SA/NSA`、`2CC/3CC NR-CA`、`LTE-CA`、PCC/SCC 各载波频段/ARFCN/精确带宽/PCI 与同频/异频邻区。
  - **双卡锁频段 & 锁小区**：支持网络模式（自动 / 仅 4G / 5G SA / 5G NSA）、EN-DC、LTE/NR 频段勾选锁定（持久化防 `qcrild` 覆盖 + 开机自动重放）、NR/LTE 小区锁定查看/手动输入锁定/邻区一键锁定与一键解锁（兼容 `PCI`、`ARFCN-only` 与 `Multi-PCI type=3`）。
  - **双卡设备与 SIM 身份**：QMI DMS `0x0025` / UIM `0x0B` (`EF_ICCID`/`EF_IMSI`) + Android `/data/user_de/0/.../telephony.db` 多级读取双卡 IMEI / IMSI / ICCID / 本机号码。
- **热点、流量与多核网络加速**：
  - 精确区分 AP 与 STA 接口，避免热点未开启时误扫 `wlan0` 产生幽灵客户端；
  - 支持 TCP BBR/Cubic 切换、`rmnet_data*`/`wlan*`/`swlan*` RPS/XPS 分流，以及 Surfing `mihomo`/`clash`/`sing-box` 全线程超大核（CPU6/7）绑定。
- **开箱即用**：内置验真版 Aurora 1.4.0 主题与多语言包；首次初始化通过国内四镜像（清华 TUNA / 中科大 USTC / 上交 SJTUG / 官方）轮询验真自动部署。
- **支持模块内一键更新**：已配置 `updateJson`，可在 SukiSU / KernelSU 管理器模块页直接检测更新。

---

## 安装与使用

### 方式一：首次安装（推荐）
1. 从 [Releases](https://github.com/Akenari011/openwrt-ksu/releases) 下载最新 `openwrt-ksu-v*.zip`。
2. 在 **SukiSU / KernelSU 管理器 → 模块 → 从本地安装** 刷入并重启。
3. 在模块列表点击 **「打开 / WebUI」**，点击 **「初始化 / 安装 OpenWrt」**（约 1 分钟自动拉取 OpenWrt 25.12.7 rootfs 与全部 LuCI 组件）。
4. 完成后直接访问 `http://127.0.0.1:8080`（开启热点后也可通过热点网关 `:8080` 访问）。

### 方式二：已有安装免重启热更新
保留已安装的 149 个包与全部配置，仅刷新宿主机二进制与容器叠加层并自动重启守护进程：

```sh
B=/data/adb/bixi_openwrt M=/data/adb/modules/bixi_openwrt BB=/data/adb/ksu/bin/busybox; \
"$B/bin/bixi-owrtd" exec -- /usr/bin/curl -fL --retry 3 -o /run/bixi-owrt/update.zip \
  "https://github.com/Akenari011/openwrt-ksu/releases/latest/download/openwrt-ksu-v1.0.0-r6.zip" && \
("$B/bin/bixi-owrtd" stop || true) && \
"$BB" unzip -o "$B/run/update.zip" -d "$M" && \
rm -f "$B/bin/bixi-owrtd" "$B/run/update.zip" && \
cp -f "$M/bin/bixi-owrtd" "$B/bin/bixi-owrtd" && \
chmod 0755 "$B/bin/bixi-owrtd" "$M/bin/bixi-owrtd" && \
cp -f "$M/assets/overlay.tar.gz" "$B/assets/overlay.tar.gz" && \
"$B/bin/bixi-owrtd" bootstrap
```

### 常用调试命令
```sh
/data/adb/bixi_openwrt/bin/bixi-owrtd status      # 查看容器、端口与热点状态
/data/adb/bixi_openwrt/bin/bixi-owrtd qmi-probe   # 探测双卡 QMI 锁频/锁小区/5G-A 载波聚合与 cgroup
/data/adb/bixi_openwrt/bin/bixi-owrtd shell       # 进入 OpenWrt 容器 ash 终端
```

---

## 本地构建

依赖：Go 1.24+、Python 3、Node.js（用于前端 JS 语法检查）。

```bash
chmod +x build_module.sh
./build_module.sh
# 产物输出至 dist/openwrt-ksu-<version>.zip
```

---

## 来源与致谢

- **[dikeckaan/mu300-linux](https://github.com/dikeckaan/mu300-linux)**（[`minikano-openwrt-feats`](https://github.com/dikeckaan/mu300-linux/tree/minikano-openwrt-feats) 分支）：本项目网页看板与核心管理界面（`luci-app-mu300`）直接衍生自此项目，由衷感谢原作者 **[dikeckaan](https://github.com/dikeckaan)** 以及维护者 **[kanoqwq (minikano)](https://github.com/kanoqwq/mu300-linux)** 与社区贡献者在 OpenWrt 5G 看板、蜂窝锁定、短信、流量与设备管理方面的长期投入与开源分享。
- **[OpenWrt](https://openwrt.org/)**：轻量级路由器发行版与 LuCI 框架。
- **[eamonxg/luci-theme-aurora](https://github.com/eamonxg/luci-theme-aurora)**：现代化 Aurora 主题与配置插件。
- **[btsearch/bunnylock](https://github.com/btsearch/bunnylock)** & **[Fronsipswu/qcom-band-menu](https://github.com/Fronsipswu/qcom-band-menu)**：高通 Android `AF_QIPCRTR` QMI 锁频段、锁小区与 5G-A 基带状态协议参考。

## 许可证

本项目遵循 MIT 许可证发布，并完整保留上游项目（`dikeckaan/mu300-linux`）及各内置开源组件的原始版权声明，详见 [LICENSE](LICENSE)。
