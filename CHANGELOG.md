# Changelog

## v1.0.0-r6
- **修复已锁定小区「解锁 NR / 解锁 LTE」按钮不可点击**：移除误加的 `.locked` 样式类（该类在 `common.js` 中包含 `pointer-events:none` 导致点击穿透失效），改用高对比可点击按钮并采用 `closest()` 事件委托，下发后实时生效。
- **加固 QMI 频段全掩码回读与双 TLV 同步**：回读时同时核对 `ExtLTE (0x23)`、`LTE64 (0x15)`、`NR_SA (0x2C)`、`NR_NSA (0x2D)` 与 `NR_Combined (0x28)`（并精确处理 `LTE64` 不含 `>64` 频段的边界），写入 `<=64` LTE 频段时同步更新 `0x24` 与 `0x15`；在 `qmi-probe` 新增 `ssp_tlvs` 原始 TLV 诊断摘要。
- **修复邻区监测假转圈与 `rat` 大小写**：统一 QMI/Android 邻区 `rat` 为小写 `nr`/`lte` 以匹配前端排序与一键锁定按钮，消除每 5 秒后台续期导致的持续「正在更新…」状态，并优化竖屏手动小区锁定输入栏布局。

## v1.0.0-r5
- **原生 QMI NAS 5G-A / 载波聚合实时采集**：直连高通基带 `0x0024` / `0x004D` / `0x0031` / `0x00D2` / `0x0148` / `0x00AC` / `0x004F` / `0x0043`，完整显示 `5G-A SA/NSA`、`2CC/3CC NR-CA`、`LTE-CA`、PCC/SCC 各载波频段/ARFCN/带宽/PCI 与真实同频/异频邻区。
- **网络锁定页完整锁小区支持**：恢复 `#mud-lockedcells` 已锁定小区列表与一键解锁按钮（兼容 `PCI`、`ARFCN-only` 与 `Multi-PCI type=3`），新增手动 NR/LTE 小区锁定输入栏并恢复邻区逐行锁定；修复仅锁定 SA 或 NSA 单侧频段时显示「自动」的问题。
- **双卡 SIM 身份补全**：修复 Android 14-17 `telephony.db` 位于 `/data/user_de/0/` 的路径差异，并接入原生 QMI UIM (`0x0B`) `EF_ICCID`/`EF_IMSI` 与 DMS `MSISDN`。
- **根治热点未运行幽灵客户端**：修复 `dash.uc` 在 AP 未运行时回退扫描 `wlan0 (type managed)` 的问题。
- **独立仓库与在线更新**：迁移至独立仓 `Akenari011/openwrt-ksu`，加入 `update.json` 支持 SukiSU / KernelSU 模块页一键检测更新。

## v1.0.0-r4
- 零依赖纯 Go `AF_QIPCRTR (42)` 原生 QMI DMS/NAS 协议栈（锁频段、锁小区、双卡 IMEI）。
- 主动迁出 SukiSU App 冻结 cgroup (`0::/`) 与 `oom_score_adj=-500`，`uhttpd` 并发从 `-n 3` 提升至 `-n 16`，彻底解决后台冻结与加载转圈。
- 修复 RPS/XPS 与 Surfing `mihomo`/`clash` 超大核 (CPU6/7) `SYS_SCHED_SETAFFINITY` 绑定。
- 热点探测缓存与 `iw station dump` 权威客户端过滤。

## v1.0.0-r1 ~ r3
- 初始版零泄漏 `CLONE_NEWNS|CLONE_NEWUTS` 容器架构，OpenWrt 25.12.7 + Aurora 1.4.0 + `luci-app-mu300` 仪表盘。
- 国内四镜像 `apk` 自动轮询重试与索引验真，修复单文件 `copyTree` 拷贝问题。
