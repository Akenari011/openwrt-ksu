# Changelog

## v1.0.0-r12
- **彻底根治容器 `container.log` 连续 `Segmentation fault`（`ucode` `uloop.handle` UAF 崩溃）**：
  - 查明 OpenWrt `ucode` 在 `uloop.handle` 回调栈帧内直接调用 `reader.delete()` 会触发 `uc_uloop_handle_cb` 堆释放后使用（UAF）导致 `SIGSEGV`。
  - 新增零 `uloop` 同步客户端模块 [`bixi_bridge.uc`](overlay/bixi-overlay/usr/share/ucode/mu300/bixi_bridge.uc)（基于 `socket.poll` 与 `clock(true)` 单调时钟，严格检测 `ready[0]?.[1]` revents 位掩码规避 `openwrt/luci#8892` 超时误判），供 `bixi-bridge-call` / `bixi-sms` / `apn` / `sim-pin` 统一复用。
  - 重构 [`bixi-modemd`](overlay/bixi-overlay/usr/libexec/bixi-modemd)：所有句柄释放延迟至 `uloop.timer(0, ...)` 下一轮事件循环执行、顶层持久化全部 `ubus`/信号/定时器引用防 GC、`signal` 在 `req.defer()` 前检查并发防重入；并修复 `bixi-sms` UTF-8 截断列错位。
- **宿主机守护并发、零唤醒待机与竞态全修**：
  - **热点固定 IP 零中断切换**：`handleHotspotFixedIpSet` 改为校验落盘后立即回包，400ms 后异步挂载 `/32` 并与 `reloadCh` 250ms 防抖合并，消除切 IP 瞬间断连或双重重启容器；同时解耦 `fixed_lan_ip` 与 `listen_lan`（允许仅向 SSH/代理提供固定 IP 而 LuCI 仅监听本机）。
  - **真正 0 唤醒 Netlink 监听器**：`startNetlinkAddrWatcher` 从每 2 秒 `SO_RCVTIMEO` 轮询改为 `epoll_create1` + 唤醒管道 + trailing-edge 350ms 防抖，且遇到 `ENOBUFS` 自动恢复不断链。
  - **并发与稳定性加固**：`BridgeServer` 增加 `closeMu` 消除并发 `Close()` 竞态、增加 32 并发连接保护并补全 `lock_get`/`cpu_apply`/`accel_set`/`euicc_*`/`sim_pin_*` 长超时白名单；`main.go` 使用 `sync.Once` 防止双信号关闭已关闭通道 panic、`container.log` 改为 `O_APPEND` 使日志轮转真正生效；`bandLocksMu` 与 `sysMu` 补全锁保护；21 处热路径正则预编译至包级变量。
- **容器服务、短信分卡转发、KSU WebUI 与卸载全修**：
  - 修复 `bixi-modemd` `sms_forward_slot_enabled` 仅查 `config.json` 导致 `per_sim` 分卡短信转发（`config.sim0.json`/`config.sim1.json`）失效；`sms-forward` 未启用转发时自适应降频至 30s 巡检。
  - 修复常驻 `rpcd` 下 `dash.uc`/`rates.uc` `ubus` 连接泄漏；`bixi_system.uc` 改用 `luci.core.statvfs` 消除高频 `df -k` fork；修复 `dash.uc` `160MHz` 频宽被截断及 `history_ready` 误判；`mu300dash` `reboot`/`poweroff` 拒绝不再假返回成功；覆写清除上游最后 3 个含 `/dev/stdin` 的 ucode 文件；修正 `unisoc-euicc` ACL 读权限。
  - 修复 KSU WebUI `bootstrap_status` 轮询永不退出（兼容 `ok`/`done` 与 `error`/`failed`）、补齐暗色输入样式与严格 RFC1918 私网 IP 校验（同步至 LuCI `bixi_wifi.js`）；`uninstall.sh` 去重防火墙清理并彻底清理固定 IP 别名与 `/data/adb/bixi_openwrt`。
- **跨高通机型去硬编码与工程全面规范化**：
  - 宿主机动态探测机型名/SoC/厂商透传至容器（`BIXI_HOST_MODEL`/`BIXI_HOST_SOC`），热点默认 SSID 与加速核掩码（`computeAccelCoreMasks`）按 `cpufreq` 拓扑自适应 SM8750 / SM8650 / SM8550 / 任意多核机型。
  - `build_module.sh` 以内容 SHA-256（`assets/bin/bixi-lpac.src.sha256`）+ `--rebuild-lpac` 取代易在 CI 误触发的 `-nt` mtime 判定；新增 `gofmt`、`bash -n`、全 `$STAGE` `/dev/stdin` 与视图存在性、WebUI 内联 JS `node --check`、版本元数据一致性门禁与 `tar --owner=0 --group=0`；统一修正仓库脚本可执行位、完善跨机型说明、动态热更新命令与第三方组件许可证披露。

## v1.0.0-r11
- **原生「热点固定主机 IP」支持（纯 Root 零侵入、不依赖 LSPosed、保留高通 IPA / BPF 硬件加速）**：
  - 新增 [`hotspot_fixed_ip.go`](cmd/bixi-owrtd/hotspot_fixed_ip.go)：检测到个人热点（`wlan2`/`ap0`/`swlan0`）开启后，自动挂载固定 `/32` 主机别名（默认 **`192.168.43.1`**，加 `noprefixroute` 且跳过与蜂窝/Wi-Fi 的冲突地址，热点关闭或守护退出自动撤除零残留）；命中内核 `table local` 规则 `0` 优先级与私网绕过，原生兼容 Box/Clash TPROXY 透明代理与 Android BPF 卸载。
  - 新增零待机功耗 **`AF_NETLINK` (`NETLINK_ROUTE`) 事件监听器**：热点开关与地址变化在 **< 1 秒** 内即时触发挂载并同步让 `uhttpd` 同时监听 `127.0.0.1:<port>`、固定 IP（如 `192.168.43.1:8080`）及原厂动态网关 IP；连接热点的设备访问 OpenWrt 后台、SSH 与代理端口从此永不漂移。
  - **三端同步配置**：KSU/SukiSU 模块 WebUI、OpenWrt LuCI「Wi-Fi 热点」页及 `bixi-owrtd config-set --fixed-ip <ip|off>` 均支持一键切换常用预设（`192.168.43.1` / `10.42.0.1` / `192.168.8.1` / 关闭）或自定义 RFC1918 私网 IP，修改即时生效且**无需重启 Wi-Fi 热点**。
  - **Wi-Fi 7 (802.11be MLD) 状态准确识别**：`detectHotspotRuntime` 新增 `MLD with links:` 检测，5 GHz Wi-Fi 7 热点不再显示为 Wi-Fi 6，与 `hyperos-wifi7-hotspot` 完美联动。

## v1.0.0-r10
- **彻底修复解锁小区/切换频段锁后整机无小区、显示 `无应答 / bridge request timed out` 的致命死锁**：
  - **根因**：`handleLockSet` 在持有不可重入互斥锁 `qmiOpMu` 时（`defer` 释放前）调用了 `invalidateModemCache()`，而 `invalidateModemCache()` 内部再次获取 `qmiOpMu.Lock()`，触发 100% 必现的 Go 自死锁（包括手动锁频/解锁小区和开机自动重放频段锁），永久堵死后续所有 `qmi_status` / `lock_get` / `lock_set` 请求。
  - **架构级根治**：将内存缓存锁 `qmiCacheMu` 与硬件 QMI 事务锁 `qmiOpMu` 彻底解耦（`invalidateModemCache` 与所有缓存读取绝不再获取 `qmiOpMu`），并将 `handleLockSet` 的 `qmiOpMu` 临界区收敛至调用 `invalidateModemCache()` 之前；所有 QMI 缓存查询（`queryQmiLiveStatus` / `queryQmiBandCaps` / `queryQmiSimIdent`）补充双检锁及空结果 60s 短缓存；新增并发死锁回归单测 `TestInvalidateModemCacheNeverDeadlocksUnderQmiOpMu`。
- **彻底修复 `bixi-bridge-call` / `bixi-sms` / `sim-pin` / `apn` 客户端超时失效导致僵尸进程堆积**：
  - 将 OpenWrt ucode 上可能被忽略的阻塞 `SO_RCVTIMEO` 替换为与 `bixi-modemd` 一致的 `uloop.timer` + 非阻塞 `ULOOP_READ` 事件循环，确保任意异常下均严格按时返回超时错误并退出。

## v1.0.0-r9
- **彻底修复真机实测四大故障（制式误判 / 网速恒 0 / 短信串卡 / 热点主机名）**：
  - **严格 3GPP 制式铁律**：彻底修复纯 4G LTE B3 驻网时因基带 `0x00AC` 残留缓存或孤立 RSRP 被误判为 5G/5G-A 的问题；明确区分 `5G-A`（仅纯 SA 多载波 NR-CA 或 SA `NR_ADVANCED`）、`5G SA`、`5G NSA`（LTE 锚点 + 实激活 NR SCG）、`4G+`、`4G`，彻底消除不合 3GPP 标准的「5G-A NSA」文案，同时严格保留真 NSA 检测绝不一刀切；补全 `n41`/`n28` 重叠 ARFCN 频段优先匹配与全量 LTE 频段表。
  - **彻底修复实时上下行速率恒为 0**：修复 OpenWrt ucode `rates.uc` / `dash.uc` / `traffic-policy` / `traffic-alert.uc` 中 `int("0x1003") === 0` 导致所有 UP 网卡被跳过的问题；修正 `parseConnectivityRoutesFull` 将无 `NOT_VPN` 标记的物理口误杀及 `NOT_SUSPENDED` 解析错误，并新增测速网卡名徽标与离线清空波形。
  - **彻底修复双卡短信隔离与真删**：修复 Android 17 真机 `dumpsys isub` 输出中 `iccId=******[****]` 内嵌方括号截断正则导致无法识别双卡 `subId`、进而回退 `1=1` 混显两卡短信的问题；短信页新增显式卡槽标题、翻页加载更多、`unload()` 清理轮询与传 `'1'` 真正同步删系统短信；修复 `bixi-sms` 空白 `next_id` `NaN` 与 UTF-8 截断乱码；修复 QMI WMS `encodeGsm7Bit` 7-septet CR 填充。
  - **热点客户端 iPhone 主机名反查与真二维码**：通过 `dumpsys tethering` / `dumpsys network_stack` 及本地 UDP 5353 单播 mDNS PTR 反查自动解析 iPhone / macOS 设备名；新增纯 Go 零依赖 ISO/IEC 18004 QR PNG 生成器直接渲染扫码连 Wi-Fi 二维码；修正首页客户端 `↓下行 ↑上行` 方向及加密中文名；移除 Android SoftAP 不可生效的假发射功率/代际编辑框改状态卡只读展示。
- **全仓逐按钮逐字重审与系统级加固（rpcd / ucode / Go / C / LuCI / WebUI）**：
  - **消除容器 `/dev/stdin` 与 rpcd schema 陷阱**：修复 `bixi-wifi`、`unisoc-network-performance`、`euicc` 中 `"Boolean"`/`"Number"`/`"Array"` 非法 rpcd schema；覆写 `mu300dash`、`forward-*.uc`、`apn`、`sim-pin`、`bixi-bridge-call`、`traffic-policy` 全面清除 ucode `/dev/stdin` 读取并改为标准 `fs.stdin.read` 与安全 Unix Socket / stdin 管道传参（保护激活码、PIN、APN 密码零命令行泄露）。
  - **eSIM (eUICC) 深度加固**：C 驱动 `bixi-lpac-qmi-qrtr.c` 补 `EAGAIN` 处理并扩展 ISO/IEC 7816-4 逻辑通道至 `1..19`；移出误放 ISD-R 的 `euiccESTK`、补 `Xesim` AID；放行代理 Fake-IP (`198.18.0.0/15`, `fc00::/18`) 与 NAT64 (`64:ff9b::/96`)；用户拒绝安装预览预留 5 秒下发 `ES9+.CancelSession` 防锁死一次性激活码；前端移除假 `AT+CSIM` 下拉、修复 `fail()` 业务错误死锁与粘性 `euDisabled`、支持失败通知明细展示与 `current` 任务续接。
  - **网络锁定 / 流量 / SIM / APN / CPU / TTL / 电池全修**：网络锁定补入「仅 5G SA (`nr_only`)」与 NR 手动锁小区频段下拉、消除空白确认弹窗并加防重入锁；流量页在 Android 永远初始化双卡账本并在失活重激活时重置基线防共享网卡重复计费；APN 页支持双卡切换、APN 必填校验与系统预置保护；CPU 温区按 `z.id` 唯一匹配解决同名传感器串写，核心开关补确认框，电池页移除展锐失效充电卡片并实现静默轮询；TTL 联动 `tether_offload_disabled` 防硬件卸载绕过；`device-usb` 对齐 Go 路径并自动清理未插线超时 `pending`。
  - **待机超低功耗优化与 KSU WebUI 加固**：后台未启用短信转发时停跑定期 `bixi-sms sync` 并将容器巡检拉长至 30s；宿主机 `bixi-owrtd` 待机降频至 30s 自适应巡检；KSU WebUI 拆出独立服务日志框、采用 `bootstrap --bg` 脱离 App cgroup 防 HyperOS 切后台冻结、改用自绘确认弹窗与 `am start --user 0` + 一键复制地址；新增 `state/overlay.manifest` 升级自动清理废弃文件，打包脚本 `build_module.sh` 内置全量 `go test -race` / `sh -n` / `node --check` / rpcd & `/dev/stdin` 静态门禁。

## v1.0.0-r8
- **Android 原生 eSIM (eUICC) 全功能真实现（读卡 / 切卡 / 启停 / 重命名 / 删除 / 激活码下载 / 通知处理）**：
  - 基于上游 `estkme-group/lpac v2.3.0` 静态交叉编译零外部动态库依赖的 ARM64 `bixi-lpac`（内置零依赖 `AF_QIPCRTR` QMI UIM `qmi_qrtr` APDU 驱动与 `http/stdio` 驱动，新增可复现构建脚本 `scripts/build_bixi_lpac.sh`）。
  - 在 `bixi-owrtd` 中新增 [`android_euicc.go`](cmd/bixi-owrtd/android_euicc.go) 异步任务机与 SM-DP+ HTTPS 执行器：通过 `//go:embed` 内嵌 GSMA / 中国运营商 / Entrust 三份根证书（并兼容 Android 14–17 `/apex/com.android.conscrypt/cacerts` 系统 CA），采用 `detectAndroidDNS()` 自定义解析器彻底解决 Android 无 `/etc/resolv.conf` 域名解析难题，内置防 SSRF 公网 IP 校验、交互式下载预览确认（精准单字节 `y`/`n` 通信）、多 AID 自动探测（含 ESTK.me SE0/SE1 与 9eSIM/5ber 兼容 AID）及切卡后 Modem SIM REFRESH 退避回读。
- **彻底修复短信收件箱空白**：
  - 新增 `pickBestAndroidDB` 按数据库 + WAL 总大小自动选择真实库，优先 `/data/data/com.android.providers.telephony/databases/mmssms.db`，解决 HyperOS 4 下 `/data/user_de/0/.../mmssms.db` 4 KB 空占位文件覆盖 2 MB 真短信库导致短信页空白的问题；同时为历史换卡/无 `sub_id` 短信增加安全回退并添加 SQLite 2s busy timeout。
- **彻底修复流量管理页统计失效与快捷控制「数据连接」变灰**：
  - 修复 HyperOS 双卡下读取 `settings get global mobile_data` 残留旧值 `0` 反向覆盖 per-sub `mobile_data<subID>` 开关、并将已连接的 `rmnet_data3` 误抹杀为 `iface: null / data_enabled: false / data_state: disabled` 的问题；当 `dumpsys connectivity` 实证存在活跃 `CELLULAR + INTERNET` 网卡时以真实连网状态为准，同时防止仅 VoLTE IMS 在线时误回退；`traffic` 守护进程同步增加 `default_iface` 兜底。
- **修复热点客户端与 DHCP 租约 IP 显示为 `0.0.0.0`**：
  - 修复 `reIpNeigh` 正则强制匹配 `dev <iface>` 而 `ip -4 neigh show dev wlan2` 输出不含 `dev` 列导致全部客户端 IPv4 匹配失败的问题；补充 `/proc/net/arp` 与 `dumpsys tethering` 租约主机名/IP 兜底，并禁止写入无效 `0.0.0.0` 假租约。
- **修复容器启动瞬间竞态**：
  - 将 `bixi-container-init` 中 OpenWrt BusyBox 不支持的小数 `sleep 0.1`/`0.3` 替换为 `usleep`，并在启动 `uhttpd` 前等待 `unisoc.traffic` / `mu300dash` 核心 `ubus` 对象注册就绪（最多 1.5s），彻底消除重启瞬间打开页面偶发「流量统计服务暂不可用」。

## v1.0.0-r7
- **全量真实现高通 QMI 扩展协议栈（WMS / UIM / DMS / NAS）**：
  - **短信真收发与真删**：新增原生 `AF_QIPCRTR` QMI WMS (`0x05`) 3GPP SMS-SUBMIT PDU 编码器（支持 GSM-7、UCS-2 中文与 8-bit UDH 多段长短信分片），实现双卡独立真发短信并同步写入系统发件箱；修复 Android 14–17 `/data/user_de/0/.../mmssms.db` 路径探测，接入 `content delete` 真删宿主机短信；修复短信转发代理 Fake-IP (`198.18.0.0/15`) 拦截误杀。
  - **SIM 卡管理真实现**：接入 QMI UIM (`0x0B`) 实时读取双卡插卡/电源/PIN/PUK 剩余次数，完整支持 PIN 启停/验证/修改、PUK 解锁、按槽独立单卡断电/上电，以及通过 `cmd phone set-default-data-sub-id` 真切换默认上网卡。
  - **基带软复位与漫游/APN 真实现**：快捷控制「重启调制解调器」改为 QMI DMS (`0x002E`) `LOW_POWER -> ONLINE` 软复位（不断热点、约 10–30 秒重连）；数据漫游开关直连 `Settings.Global.data_roaming`；APN 管理接通 `content` 增删改切并按当前 SIM PLMN 过滤。
  - **QMI NAS 5G-A / 锁频锁小区深度加固**：修复双卡 IMEI/SIM 绑定防串槽、补全 `NRMode=3 (Disabled)` 与 3 位 MNC (`TLV 0x22`)、隔离 5G SA 下 `0x00AC` 旧缓存防误判 NSA、NSA 双 RAT 独立补齐 PCI/带宽、新增 FDD=15kHz / TDD=30kHz / mmWave=120kHz 自动 SCS 推断与手动 SCS 选择下拉、支持 `EARFCN=0` 与全量 NR/LTE 频段表。
- **宿主机热点、网络加速、TTL 与 CPU 全面做真**：
  - **Android 真热点管理**：解析 `/data/misc/apexdata/com.android.wifi/WifiConfigStoreSoftAp.xml` 读取真实 SSID/密码/WPA2-WPA3/频段/隐藏状态；应用配置同步下发 `cmd wifi start-softap`；踢人真调 `iw dev <ap> station del <mac>`；二维码弹窗兼容 `payload`/`qr_text` 并支持一键复制。
  - **流量、仪表盘与网速全修**：路由解析隔离 `LocalLogs:` 历史段与 IMS 专网并输出 `default_interface`，实时网速自动跟随 Wi-Fi / 蜂窝默认出口（且单次抖动不清空曲线）；流量账本动态追踪活跃 `rmnet_dataN` 并在切卡时先建基线防暴增；聚合读取 Android `/sys/class/power_supply/battery` 防双电芯功率翻倍/反转；容器 `system.info` 补全 `root`/`tmp` 空间并新增只读 `network.interface.dump`、`log.read` 与安全 `/sbin/logread`（零碰宿主机 `/dev/log` 与 `/proc/kmsg`）。
  - **TTL 与加速安全加固**：IPv6 TTL 规则自动豁免 ICMPv6 133–136 (NDP/RA/RS) 并实测内核链存活状态；动态探测 `nft flowtable`（不支持时诚实提示由高通 IPA/eBPF 硬件通道加速，绝不误报避让暂停）；后台 8 秒巡检自动热刷 DNS 并补绑重启后的 `mihomo` 至超大核；TCP 关闭自定义后恢复宿主机原始 `default_qdisc`。
  - **CPU 真基线、温区与核心持久化**：启动抓取真实频率基线供「恢复启动基线」精确还原；读取 `/sys/class/thermal` 真实传感器并默认展开；支持核心开关持久化与开机自动回放；在高通设备上自动隐藏无效的展锐调压卡片。
- **容器与工程架构彻底重构**：
  - 优先采用容器私有 `pivot_root` 净化 `/proc/mounts`（平滑回退 `chroot`），内置 `ip-full` 与 `conntrack`，容器内拉起轻量 `crond`（保留 `/etc/crontabs`）使 LuCI「计划任务」真实可用；裁剪高危 `flash`/`attendedsysupgrade` 及无效宿主机服务菜单；修正 `esim` 菜单排序防抢占「网络锁定」默认页。
  - `daemon.lock` (`flock`) + PID 归属校验 + 指数退避 + 日志 2MB 轮转；`customize.sh` 支持 `--offline` 快速离线升级与防 `ETXTBSY`；`uninstall.sh` 彻底清理宿主机 `BIXI_OWRT_TTL` 链与 `nft bixi_accel` 表；模块 WebUI 增加编辑端口保护、`bootstrapping` 状态续接与局域网空密码安全提醒。
  - 彻底清除 `build_module.sh` 中全部脆弱的 Python 字符串替换逻辑，所有改动均作为一等源码正式落盘在 `overlay/bixi-overlay/`，新增全量 `sh`/`json`/`js` 静态检查并扩充 Go 回归单测。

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
