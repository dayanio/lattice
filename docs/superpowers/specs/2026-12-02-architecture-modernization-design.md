# Lattice 架构演进总纲：数据面提速、边界解耦与单端口收敛

**日期**：2026-12-02  
**状态**：Draft（待确认后按 Phase 拆分为独立 PR 推进）  
**适用范围**：`latticed`（Standalone 主路径）、`lattice` Agent、`internal/relay`、`apple/engine`（含 `embedded` / `tvoslib`）

---

## 1. 背景与目标

经过前序迭代，Lattice 的隧道打通链路（ICE + WireGuard + QUIC/TCP Relay + X25519 节点鉴权 + 用户态 `EmbeddedEngine` / `tvoslib`）已基本成型。随着 Standalone 部署与嵌入式客户端（如 zinora 媒体直连、跨网投屏）成为核心落地场景，当前架构暴露出四类主要瓶颈：

1. **数据面热路径开销高**：入站每包堆分配 + 双拷贝，且 `DefaultBind` 每次只收 1 包、Darwin 侧 `BatchSize() == 1`，制约 4K 高码率串流与移动端 GC/RSS 水位。
2. **安全与部署默认值不够健壮**：嵌入式 NATS 匿名监听 `0.0.0.0:4222`；`latticed` standalone 未启 QUIC Relay 且默认广播 `127.0.0.1:6266`；SQLite 默认落盘在进程 CWD（`lattice.db`）。
3. **包边界双向耦合与全局可变状态**：`internal/agent` 与 `internal/server` 相互 import；`agentconfig.Conf`、`BindInterfaceName` 等全局变量直接被 `apple/engine` 和 `embedded` 改写，阻碍 SDK 多实例与轻量化编译。
4. **控制面端口割裂与依赖过重**：HTTP `:8080` + NATS `:4222` + Relay `:6266` 三套端口难以统一过反代/CDN；主进程携带完整 `k8s.io/*` + `controller-runtime` + `nats-server/v2` 依赖树。

### 总体目标

按“**先提数据面并堵安全口 → 再解耦边界 → 再收敛信令 → 最后剥离 K8s 依赖**”的顺序分 4 个独立阶段推进，**每阶段独立短命分支、独立验证、独立 PR 合入 `master`**。

---

## 2. 代码现状核查与纠偏

为避免改造走弯路，以下事实已对照当前 `master` 核实：

| 事项 | 代码现状 | 改造策略 |
|------|---------|---------|
| **QUIC Datagram 中继** | `internal/relay/relay_client_quic.go` 与 `relay_server_quic.go` **已实现** RFC 9221 QUIC Datagram（`EnableDatagrams: true`） | 无需重写；补齐 `latticed`、`node.go`、`apple/engine` 默认接线、TLS 校验与热路径池化 |
| **`internal/server/reconcilers`** | 该目录是 **Standalone（DB-backed）调谐器**（身份/策略 TTL + NetmapBuilder） | **保留为主路径**；真正要剥离的 K8s 代码在 `internal/agent/controller`、`internal/server/controller`、`internal/server/resource`、`api/v1alpha1` |
| **`prometheus/client_golang`** | 非重复采集库；仅在 `vm_adapter.go`、`service/monitor.go`、`pkg/utils/vm/query.go` 用作 PromQL HTTP 查询客户端 | 替换为极简标准库 HTTP client（`/api/v1/query_range`）后移除依赖 |
| **Darwin `BatchSize()`** | `internal/agent/infra/conn.go#L313-L318` 在非 Linux 直接返回 `1` | 批量收包改造必须同步放开 Darwin `BatchSize()`，否则 Apple 端无收益 |
| **嵌入式 NATS 鉴权** | `internal/agent/nats/embed.go#L26-L39` 监听 `0.0.0.0:4222` 且无鉴权 | Phase 1 立即加固（默认 `127.0.0.1` 或强制 token），Phase 3 彻底替换为 `/ws/signal` |

---

## 3. 分阶段改造方案

### Phase 1：数据面提速 + P0 安全加固 + QUIC Relay 接通

**目标**：最小改动获得最高吞吐/GC 收益，同时堵住嵌入式 NATS 匿名监听并接通 QUIC Datagram 默认链路。  
**建议分支**：`feat/dataplane-perf-and-quic-default`

| # | 任务 | 说明 | 关键文件 |
|---|------|------|---------|
| 1.1 | `FilteringUDPMux` 收包池化 | `readLoop()` 用 `sync.Pool` 复用固定切片（如 2048B）；`makeReceiveIPv4/6` 消费后归还，channel 满丢包分支同样归还防泄漏 | `internal/agent/infra/mux_filter.go`、`internal/agent/infra/conn.go` |
| 1.2 | `DefaultBind` 批量收包 + 放开 Darwin `BatchSize` | `makeReceiveIPv4/6` 首包阻塞后用非阻塞 `select` 一次性 drain `passThroughCh` 装满 `bufs`；放开 Darwin `BatchSize()`（如 `conn.IdealBatchSize`）；减少每包 `RelayEndpoint` 分配 | `internal/agent/infra/conn.go` |
| 1.3 | `latticed` 与客户端接通 QUIC Relay | Standalone `latticed` 同步启动 `QUICServer`；`node.go` 与 `apple/engine` 优先走 QUIC Datagram 并支持回退 TCP；池化 `QUICClient.Send` 的 `makeFrame`；修复 `InsecureSkipVerify`（支持 CA/指纹校验） | `cmd/latticed/cmd/latticed.go`、`internal/agent/node.go`、`apple/engine/engine.go`、`internal/relay/relay_client_quic.go` |
| 1.4 | gVisor 桥接层去 64KB 分配 | `udpBind.Read()` 去除每包 `make([]byte, 65535)`，改为池化或按 MTU 分配 | `internal/agent/gvisor/wg_bridge.go` |
| 1.5 | Linux `ReadBatch`（可选加 UDP_GRO） | 在 `FilteringUDPMux` Linux 实现中接入 `ipv4/ipv6.PacketConn.ReadBatch`；如启用 `UDP_GRO`，需先按 `gso_size` 拆包再执行 `stun.IsMessage` 分类 | `internal/agent/infra/mux_filter.go`（+ `_linux.go`） |
| 1.6 | 嵌入式 NATS 临时安全加固 | 默认绑定 `127.0.0.1` 或要求配置鉴权 token，禁止未鉴权暴露 `0.0.0.0:4222` | `internal/agent/nats/embed.go` |

**退出标准**：
- `bench/go/mux_filter_test.go` 与新增 `DefaultBind` 批量收包 benchmark 显示热路径 `allocs/op` 显著下降（目标接近 0）；
- `make lint && make test` 全绿；
- Standalone `latticed` 下客户端默认可走 QUIC Datagram 中继，且能正常 fallback 到 TCP；
- 嵌入式 NATS 不再匿名暴露在 `0.0.0.0`。

---

### Phase 2：消除全局状态 + 包边界解耦（`internal/dataplane`）

**目标**：切断 `internal/agent` ↔ `internal/server` 双向依赖，消除全局可变配置，使 `apple/engine` / `embedded` / `tvoslib` 成为干净的独立嵌入式 SDK。  
**建议分支**：`refactor/dataplane-boundary-and-no-globals`

| # | 任务 | 说明 | 关键文件 |
|---|------|------|---------|
| 2.1 | 抽离公共底座包 | 将 `internal/agent/config`、`internal/agent/log` 迁出至共享包（如 `internal/config`、`internal/log`），消除 `server → agent` 反向依赖 | `internal/agent/config/`、`internal/agent/log/`、`internal/server/run.go` |
| 2.2 | 建立 `internal/dataplane` | 收编 `internal/server/transport`（Probe、ICE/Relay dialer、状态机）、`internal/agent/infra`、`internal/agent/wireguard`；**硬约束：`dataplane` 严禁 import 任何 `internal/server/*` 包** | `internal/dataplane/`（新建）、`internal/server/transport/`、`internal/agent/infra/` |
| 2.3 | 消灭数据面全局可变状态 | 移除 `apple/engine`、`embedded`、`conn.go` 对全局 `agentconfig.Conf` 与 `BindInterfaceName` 的读写，改为结构体字段显式注入，支持同进程多实例与并发测试 | `apple/engine/engine.go`、`apple/engine/embedded/engine.go`、`internal/agent/infra/conn.go` |
| 2.4 | 轻量客户端 DTO 解耦 | 让 `apple/engine`（含 `embedded` / `tvoslib`）仅依赖 `dataplane` 与轻量 HTTP/WS 控制面客户端 DTO | `apple/engine/`、`internal/agent/node.go` |

**退出标准**：
- `go list -f '{{.Imports}}' ./internal/dataplane/...` 不包含任何 `internal/server` 路径；
- `apple/engine/embedded` 可在单测中同进程并发启动两个独立 `EmbeddedEngine` 实例无数据竞争（`go test -race` 绿）；
- `apple/Scripts/build_tvos_lib.sh` 与 `make lint && make test` 通过。

---

### Phase 3：信令收敛（443 WebSocket 替代嵌入式 NATS `:4222`）

**目标**：消灭公网 `:4222` 端口穿透障碍，统一复用 443 HTTPS + JWT 鉴权，并移除嵌入式 NATS 及其 JetStream 落盘。  
**建议分支**：`feat/ws-signaling-replace-nats`

| # | 任务 | 说明 | 关键文件 |
|---|------|------|---------|
| 3.1 | 补全 `SignalService` 接口 | 将 `node.go` 直接依赖的 `Subscribe`、`SubscribeRaw`、`SubscribeRawPayload`、`SetReconnectedHandler` 收进 `SignalService` 接口；消除 `ingress.go` 对 `*nats.NatsSignalService` 的类型断言 | `internal/dataplane`（原 `internal/agent/infra/transport.go`）、`internal/agent/node.go`、`internal/agent/ingress.go` |
| 3.2 | 服务端 `/ws/signal` + 内存 EventBus | 在 Gin HTTP Server 新增 `/ws/signal`（复用现有 JWT 鉴权、Ping/Pong 保活、断线重连）；服务端内部广播走内存 EventBus（`NodePresenceStore` 已为纯内存） | `internal/server/server/`、`internal/server/nats/presence.go` |
| 3.3 | 客户端 `wsSignalService` & `castcmd` 迁移 | 实现 `wsSignalService`（自动重连 + 退避）；将 `cmd/castcmd` 和审计消费链路切离 NATS | `internal/dataplane`、`cmd/castcmd/main.go`、`internal/server/controller/audit_consumer.go` |
| 3.4 | 移除嵌入式 NATS | 稳定后从 `latticed` 与 `go.mod` 移除 `nats-server/v2`、`nats.go` 及 `data/nats-jetstream` 目录逻辑 | `cmd/latticed/cmd/latticed.go`、`internal/agent/nats/embed.go`、`go.mod` |
| 3.5 | （加分项）`/ws/relay` 443 兜底 | 在同一 HTTP Server 挂载 `/ws/relay`，当极端内网同时封杀 UDP 与 QUIC 时走 443 兜底 | `internal/relay/`、`internal/server/server/` |

**退出标准**：
- 仅开放 443（HTTPS/WSS）+ 1 个 UDP 端口（STUN/QUIC Relay），双 NAT 节点可完成注册、信令交换、Netmap 推送、投屏指令与打洞；
- `go.mod` 不再依赖 `nats-server/v2`，`latticed` 启动不再生成 `data/nats-jetstream`。

---

### Phase 4：Standalone 一等公民化与依赖瘦身

**目标**：将 K8s 控制器从主进程剥离，消除 `service/*` 的 K8s/Standalone 双分支，规范数据目录并瘦身二进制。  
**建议分支**：`refactor/standalone-first-and-slim-deps`

| # | 任务 | 说明 | 关键文件 |
|---|------|------|---------|
| 4.1 | 剥离 K8s 控制器 | **保留 `internal/server/reconcilers`**；将 `internal/agent/controller`、`internal/server/controller`（K8s CRD 部分）、`internal/server/resource`、`api/v1alpha1` 拆到独立入口 `cmd/lattice-operator`（或通过 build tag 隔离），清理 `internal/server/service/*` 中冗余的 `client != nil` 分支 | `cmd/latticed/`、`cmd/lattice-operator/`、`internal/server/service/` |
| 4.2 | 规范 Standalone 默认值 | 引入 `--data-dir`（默认 `~/.lattice/` 或 `/var/lib/lattice/`），SQLite 默认路径迁离 CWD；`RelayAdvertiseURL` 去除硬编码 `127.0.0.1:6266` | `internal/db/db.go`、`cmd/latticed/cmd/latticed.go` |
| 4.3 | 移除 `prometheus/client_golang` | 用标准库 HTTP client 替换 3 处 PromQL 查询调用，清理 `prometheus/client_golang` 依赖 | `internal/monitor/adapter/vm_adapter.go`、`internal/server/service/monitor.go`、`pkg/utils/vm/query.go`、`go.mod` |
| 4.4 | 拆分超大文件（顺带治理） | 按职责拆分 `service/peer.go`（1390 行）与 `agent/node.go`（1011 行） | `internal/server/service/peer.go`、`internal/agent/node.go` |

**退出标准**：
- `go list -deps ./cmd/latticed` 不再包含 `k8s.io/*`、`sigs.k8s.io/controller-runtime`、`github.com/prometheus/client_golang`；
- `latticed` 二进制体积显著下降（实测对比改造前后基线）；
- Standalone 模式开箱运行不污染当前工作目录。

---

## 4. 面向 Embedded / 业务集成（如 zinora）的前置约束

若后续基于 `apple/engine/embedded` 与 `tvoslib` 落地“账号即网络身份、无感直连、远程投屏、受限分享”，需在对应阶段留意三条约束：

1. **安全边界必须在服务端/NAS 侧强制执行**：`EmbeddedEngine` 无内核 eBPF enforcer，端口/IP 白名单隔离必须由服务端侧 Lattice Agent Ingress 策略（或网关）强制拦截，并后续为短效 Token 增加最小权限 scope。
2. **第三方播放器（Infuse / VidHub）兼容取舍**：进程内 gVisor 栈仅宿主 App 可直接 `Dial`；若需服务外部 App，需评估“本地 `127.0.0.1` 代理（受 iOS 后台挂起限制）”与“系统 Network Extension”之间的产品取舍。
3. **4K 串流真机基线**：Phase 1 完成后即对 `tvoslib` / `EmbeddedEngine` 做 80~120 Mbps 真机吞吐与 RSS 内存压测，确认不触发 iOS/tvOS 内存限制。

---

## 5. 非目标（本总纲不做）

- 不重写 WireGuard 协议栈或自研 ICE 库（继续使用 `wireguard-go` + `pion/ice/v4`）。
- 不推进 K8s Operator 新特性（仅做解耦隔离，保持既有能力可用）。
- 不在本总纲内引入 L7 深度协议解析或业务层（zinora）具体功能代码。
