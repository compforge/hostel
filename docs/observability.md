# Hostel 可观测性

## 理念与概念

hostel 需要从三个层面回答同一组问题：

1. bed 当前能否接收请求、何时可以安全回收；
2. 最近一次初始化、持久化或回收是否成功；
3. 一次 execution 是否正常退出；若被终止，内核观察和发起原因分别是什么；
4. 慢或失败具体发生在哪个等待边界。

三层各有职责，不应各自发明状态和阶段：

- **日志**还原单次生命周期动作，适合排查具体 bed；
- **接口**提供当前事实和有界的最近摘要，适合控制面诊断；
- **Trace**串联入口请求、bed 生命周期和 execution，适合定位单次跨服务调用；
- **metric**聚合整体成功率和耗时分布，适合趋势与 SLO。

### 当前状态与过程记录分离

`Status` 是当前状态的唯一事实源：

- `phase=initializing|resident|evicting|purging|dormant|failed` 表示 Bed 生命周期位置；
- `readiness.status/reason/message/updated_at` 表示是否可接收数据面请求及当前等待或失败边界；
- `activity=active|idle` 表示 resident / 仍在持久化复核的 evicting Bed 当前有无 operation，由 inflight 派生；
- `evicting` + `readiness.reason=CleanupPending` 表示已经停止准入但仍持有待清理资源，只占 occupied 名额，不占 resident，也不报告 activity；
- `generation` 表示本地数据版本；
- `keepalive_at` 是可位于未来的保活计时基准，不表示真实活动；`retained_until`
  由它加 idleTTL 派生，表示自动回收的最早允许时间，有 operation 时仍不能回收；
- `inflight` 表示仍在执行的 bed 请求数。
- `executor` 表示 resident bed 当前的进程域 identity、backend 与 state；没有执行需求时可为空。

`BeginOperation` 是请求准入与并发正确性边界，不是观测 timeline。可观测性另用
`LifecycleRecord` 描述已经完成的生命周期动作，避免“operation”同时表示业务请求和
管理动作。

`Execution` 是一次命令运行的稳定身份，前台、后台和 session run 只改变等待方式，不改变
结果语义。终态由两份正交事实组成：

- `ProcessOutcome` 是 Executor 从内核 wait status 得到的 exited / signaled / lost；
- `TerminationCause` 是 execution controller 在发信号前记录的 timeout / client canceled /
  interrupted / bed teardown 等意图。没有 stop 意图的 signal 只记 external signal，不猜 OOM。

生命周期 action 包含：

- **initialize**：为一个非 resident bed Stage-in fresh / luggage / snapshot，准备 BedFS 并发布 resident；
- **persist**：串行生成新 generation、写入 store、提交持久化水位；
- **evict**：尝试持久化并移除 resident runtime，可能因并发活动而 canceled。

resident bed 只保留最近一次 initialization 和 persist。它们是有界诊断摘要，不是历史库；
evict 完成后 bed 已离开内存，因此 evict 只写日志。长期历史由日志与 Trace 承担。

### 启动时探测的参数

子系统在创建受影响的资源前完成探测，保存本次启动的选择。执行路径读取快照的
`value`，实例状态和启动日志从同一快照报告来源。探测成功记为 `source=detected`，
同时保留做出选择所用的观测，例如出口接口 MTU 或 socket 发送缓冲区字节数。
探测失败记为 `source=fallback`，记录 `reason`，并使用启动配置中解析好的回退值。
查询状态时读取已有快照。

[私有网络 MTU](network.md#私有网络-mtu) 属于 network，
[启动请求内联阈值](pillow.md#supervisor-启动请求大小) 属于 executor。
各子系统定义自己的观测字段、有效范围和适用条件。

### 生命周期接口投影

生命周期模型和准入、回收契约由 [bed.md](bed.md) 统一定义，HTTP 只投影事实。

| 接口 | 回答的问题 |
|------|-----------|
| `POST /v1/beds` | 接受 Bed 初始化；新任务返回 `202` 与 initializing readiness，已 Ready 返回 `200` |
| `GET /v1/status` | Hostel/Carrier 粒度的实例、子系统、设施、容量 pressure 与资源状态，不返回 Bed 列表 |
| `GET /v1/beds` | 全部 Bed 概要（含 initializing / failed / dormant）+ 与列表同快照的原始容量计数，不返回 pressure verdict |
| `GET /v1/beds/:id` | `status.lifecycle` 表达 Bed 生命周期，`status.subsystems` 与 `status.amenities` 分别表达 Bed 分域和关联 Tenant 状态 |
| `GET /healthz` | 实例可服务性（探活/调度用） |

bed 明细只进 `/v1/beds/:id`；`/v1/beds` 的 bed 条目保持概要。上游读到的任何字段都是 stale-tolerant hint——正确性由准入/回收点的原子复核兜底，不靠上报实时性。

## 主流程

```text
bed core
  ├─ Status：当前状态、版本、期限、活动请求数
  ├─ LifecycleRecord：action / result / source / trigger / stages
       ├─ structured logs
       └─ GET /v1/beds/:id lifecycle detail
  └─ Executor：当前进程域 identity / backend / state
       └─ Execution：identity / output / process outcome / termination cause
       ├─ SSE execution_start → stdout|stderr → execution_end
       ├─ status + cursor output API
       └─ structured logs + Trace
```

阶段按真实等待边界划分，而不是按函数数量划分：

- initialize：`stage_in_bedfs → prepare_bedfs → prepare_resident`，网络启用时另有 `prepare_network`；Stage-in 的内部等待边界另投影为 readiness reason（inspect/select/restore）
- persist：`wait_persist_lock → prepare_snapshot → persist_store → commit_watermark`

阶段集合是诊断契约。新增阶段应表示新的可行动等待边界，不能仅为某次故障增加同义概念。

## 日志

### DNS 日志

按 `bed`（调用方名称）和 `id`（本地生命周期 ID）关联 DNS 日志。
`network.dns.ready` 记录监听地址、上游、网络模式和并发、超时参数。监听地址、上游和限制参数仅写入日志。
未绑定转发器时记录 `network.dns.unmanaged`。正常释放时，等待转发器退出并写入
`network.dns.summary`，其中 `dns` 与 [Bed DNS 快照](network.md#bed-dns-观测) 同形，零查询也保留。

`network.dns.query` 对每个 allocation 的每类异常首次记录，之后每分钟最多一次。
统计计数不受限频影响。单次异常的详情只写日志。按 `stage` 和 `reason` 区分本地策略、上游、地址学习和写回。
例如 `policy/domain_denied` 和 `upstream/refused` 都会产生 REFUSED。
搜索后缀展开可产生正常的 NXDOMAIN，因此该类用 INFO，其余用 WARN。单次负响应不能证明应用解析失败。

`network.dns.query` 默认用 `qname` 记录已解析出的查询名，便于按域名定位问题。
在读取或解析查询名前发生的异常会省略该字段。API 和释放汇总始终省略查询名。

### 生命周期与执行

每个可能阻塞的 stage 在执行前写 `event=start`，结束后写 `event=finish`；action 结束时再写
一条 summary。这样即使进程卡在 store、restore 或锁等待中，没有 finish 日志，也能从最后
一条 start 判断停在哪里。

日志字段包含完整 `bed`、`action`、`stage`、`result`、`duration_ms`、`source`、
`trigger`、`failed_stage` 和错误原文。bed id 和错误原文是高基数诊断数据，只进入日志
或单 bed 接口，不进入 metric label。

日志不是稳定 API。控制面不得通过解析日志判断 bed 是否 active 或是否已持久化。

每个 execution 至少写 started 与 finished 两条结构化日志。字段包含 execution id、bed、mode、
executor id、executor backend、process outcome、exit code 或 signal、termination cause 与 duration；
不得记录 command、env 或原始输出。实际 backend 同时进入 health 和实例状态，调用方不从配置推断运行态。

带有效 span context 的生命周期与 execution 日志增加 `trace_id` / `span_id`，用于从日志跳转到
Trace；启动日志和没有上下文的后台日志保持原格式。

## Trace

Hostel 接收 W3C Trace Context 与 Baggage，并通过 OTLP gRPC 或 HTTP 导出。入站 HTTP span 使用
Gin 路由模板命名；`/healthz`、`/ping`、`/metrics`、`/metrics/watch`、`/v1/status`
不创建 span，避免探针和高频采样淹没有效请求。

领域 span 保持小而稳定：

- `hostel.execution`：覆盖前台、后台和 session execution 的完整进程生命周期；
- `hostel.bed.initialize` / `hostel.bed.persist` / `hostel.bed.evict`：覆盖一次 bed 管理动作；
- lifecycle stage 记录为 `stage.start` / `stage.end` event，不为每个函数制造 child span。

后台 initialization / execution 继承发起请求的 trace identity，但不继承请求取消信号，因此 HTTP 响应返回后仍能
完整记录命令终态。span 只包含 execution id、bed id、mode、executor id/backend、process outcome、termination
cause、exit code/signal、action/stage/result/source/trigger 与耗时；禁止写入 command、env、stdout、
stderr、路径和错误原文以外的用户数据。

非零退出、非预期 signal 和 executor lost 标记为 error；client cancel、interrupt、bed teardown、
daemon shutdown 属于预期控制动作，不把 trace 标红。启用 Trace 但未配置 endpoint 时保持 no-op；
两种 endpoint 同时存在时优先 gRPC。

supervisor backend 的 transport 失败以 `executor.transport.failure` event 和 warning 日志记录 operation、
attempt、executor/process identity 与错误原文；重连成功再记录 `executor.transport.recovered`。因此瞬态
EOF 即使被内部重试吸收也可观测。对外 execution 结果仍只暴露稳定的 `executor_lost`，不泄漏 Unix
socket 实现细节；`GetFileMetadata` 等业务操作名由调用方 span 负责。

## 接口

`GET /v1/status` 的 `instance` 只提供 Bed 压力阈值和 Bed、CPU、内存压力。
Bed 压力使用实时准入计数，读取实例状态无需扫描本地目录或构造 Bed 列表。实例网络诊断位于 `subsystems.network`。

`GET /v1/beds` 的 `beds` 提供每个本机 Bed 的概要。`instance` 提供同一快照的容量、phase/activity 计数、
保留期限、可回收状态和本地数据量，以及同步和隔离信息。

`GET /v1/status` 的 `capabilities` 声明 `bed_pillows`、`volume_persistence`、`network_policy`
和支持的 `transfer_syncs`。协议支持项和实际可用性分开报告。默认同步方式、文件传输配置状态及
传输实例 ID 分别由 `subsystems.store.default_sync`、`transfers_configured` 和 `transfer_instance_id` 提供。
v15 移除了独立的能力查询路由。

`GET /v1/beds/:id` 是单 bed 诊断入口。初始化期间先返回 phase/readiness；resident 后在基本视图之外返回：

- 当前 `generation` 和 `activity`（operations / sessions 按 kind 计数）；
- 当前 `executor`（id / backend / state；尚未创建时省略）；
- `lifecycle.last_initialization`；
- `lifecycle.last_persist`。

每条 record 包含 action 结果、来源或触发原因、起止时间、总耗时、阶段耗时和失败阶段。
接口只返回固定数量的最近摘要，不返回原始日志或无限增长的历史。

实例 health 和 status 表达 Hostel 是否可服务、实际选定的机制和当前可用能力；
不能把某个 Bed 的一次失败泛化成全实例能力缺席。文件档位、workspace 进程视图、网络
作用域、资源记账、容量准入和设施状态分别披露。`isolator_ok`、Bed Ready 或 amenity
running 都不能推导出完整隔离，语义由 [isolation.md](isolation.md) 统一定义。

状态沿领域所有者汇总，API handler 查询和组合，view 定义响应结构与纯转换：

```text
Subsystem → 全局 Status → Bed Manager ─────┐
Amenity   → 全局 Status → Amenity Manager ─┤
Host      → daemon 采集并注入的系统事实快照 ──────────┴→ Hostel 实例聚合 → /v1/status

Bed 分域 Status ───────────────────────────┐
Tenant 领域 Status → Bed/Tenant 绑定查询 ───┴→ Bed 详情组合 → /v1/beds/:id
```

Subsystem 状态分别表达期望配置、实际采用的机制与落实结果；具体结构由领域拥有。房型和 Ready 不替代这些事实，
例如 shared Network 的 Bed 详情可以报告 `egress.state=unenforced`，策略接口仍保留 `requested` 并返回 `effective=null`。共享 Chromium/MCP 出站不继承 Bed 进程网络保证。

**Subsystem Status** 表示领域的实例级报告，是粒度约定，不另抽跨领域公共类型。
各领域定义自己的具体 Status，通过子系统的 `Status()` 提供，Bed Manager 聚合所属子系统。
Amenity Manager 聚合独立设施的状态；API handler 组合两个 Manager 与 Host 快照，API view 拥有对外 schema。
`Subsystem[S]` 将读取契约与 daemon、Bed 两层 Lifecycle 放在同一个子系统协议下；
Amenity Manager 只通过适配器参与 Bed 回收，其设施全局生命周期仍直属 daemon。

| 分区 | `/v1/status` | `/v1/beds/:id` 的 `status` |
|---|---|---|
| `host` | 宿主系统事实，不代表领域已启用某项能力 | 不重复返回 |
| `subsystems` | 各领域 Subsystem Status | 各领域在此 Bed 上的实际状态 |
| `pillows` | 不展开 | 环境准备、主进程运行、就绪及 execution 事实 |
| `port_mappings` | 不展开 | Bed 内监听与 Carrier 发布映射 |
| `amenities` | 各设施全局状态 | 已绑定 Tenant 的 ID 和设施自定义状态 |

Bed 详情的 `status.lifecycle` 由 Bed Manager 提供；Tenant 状态由设施持有，查询时组合，
不复制进 Bed。Tenant Status 的字段跟随设施领域：浏览器就绪和 MCP 连接池不是同一种状态。
接口不根据 Status 推导更强的隔离保证，也不执行生命周期 hook、探测或远端 I/O。状态读取只读取已发布的内存状态，不持有慢操作的协调锁；Tenant 存在不代表设施提供强制隔离。

`GET /v1/status` 的 `schema_version` 为 `15`。修改或删除已有字段的语义时递增版本，新增可选字段时保持版本。该接口只组合 Hostel/Carrier 粒度状态，不携带 `beds` 列表；Bed inventory 由 `GET /v1/beds` 独立提供。工具选择报告位于 `subsystems.filesystem.tools`、`subsystems.network.tools` 和 `subsystems.resource.accounting.tools`；每项包含 Policy、Requirements、探测结果、是否选中及原因。`requirements.tools` 是该工具依赖的外部程序列表，与子系统的工具状态映射分别解释。

Privilege 的 credential helper 诊断字段为 `helper`。Pillow 主进程的 `phase` 表达运行阶段，独立的 `ready` 表达当前可用性；readiness 变化不终止运行实例。`host.fact` 报告 runtime、process、security_modules、
namespace_limits、kernel_features 与 ptrace 等启动事实；`host.status` 组合动态资源状态，
其中 `ports` 是 Hostel 管理的端口分配，不是系统全部监听端口。状态读取复用已有事实与资源状态，不重新探测。
`subsystems.filesystem` 报告文件隔离和
启动探测，`subsystems.privilege` 报告 daemon/Bed 用户前置条件；Network、Executor、Store、
Resource 分别拥有网络、执行、同步和资源报告。`environment` 保留实例组合探测结果，
状态接口只报告各子系统最终采用的能力、探测结果与原因，`isolation.effective` 只报告 fs/net 实际房型的较低值，使用方自行判断是否满足要求。
各子系统选择与执行环境验证的失败原因写入日志，不在实例内保存历史数组，也不进入 `/v1/status`。
文件等级使用 shared/confined/private，网络使用 shared/private；各自通过 room 映射到统一房型。Bed detail 使用准备后的领域事实，不能复用实例支持上限。
Bed 网络详情通过 `isolation.level/room` 与 `egress.state` 报告实际能力，`dns` 提供监听状态和计数。完整规则见[网络策略接口](network.md#状态契约)。
实例组合探测与各子系统独立前置条件区分。Bed inventory 与容量是摘要，不展开 Bed 或 Tenant 详情。
状态报告不披露凭据、远端存储地址或可操作其他 Tenant 的资源句柄。

`instance` 与 `beds` 由 Bed Manager 的 `InventoryStatus()` 一次聚合，`/v1/beds` 使用同一入口。
phase/activity、occupied/resident/pinned 计数与本次返回的行一致，不再分别读取原子计数器。
`retained/draining/releasable` 由 Bed Manager 推导；HTTP 只序列化。冷目录大小在锁外采样，
再按锁内的准入与清理身份过滤，属于可滞后的调度提示；活跃操作及子系统状态不构成全局事务快照。
`/healthz` 保留轻量健康与能力视图，不增加目录扫描。

Bed Manager 的 `local_cleanups` 报告已认领本地目录的清理状态和最近失败，供区分运行中、等待重试与完成。
Privilege 的 `reserved_users` 表示 per-Bed UID 池中保留的租约数，包括冷数据与待清理身份；fixed 策略不占池。
不存在的内核节点以 `value: null` 和 `read_error` 表达，与节点存在且值为 `0` 严格区分。

所有 execution 进入同一个有界 registry。status 返回结构化终态，logs 返回带 stream 与单调
sequence 的有界输出；游标落入已淘汰区间时显式返回 truncated。registry 只保留最近完成记录，
不能成为无限增长的历史库。

## Metric 边界

`/metrics` 与 `/metrics/watch` 是 OpenSandbox 兼容的目标 bed 资源 JSON，不是 Prometheus
入口。Hostel 的 OpenTelemetry 接入只导出 Trace，不导出 Metrics 或 Logs。

## 并发与正确性边界

观测只能记录事实，不能改变 bed 生命周期的并发不变式：

- 所有 Bed 级请求仍通过 `BeginOperation` 准入；
- persist 仍由 `persistMu` 串行，generation 在打包前写入 meta；
- evict 仍在 persist 后原子复核 `activitySeq` / `inflight`；
- persist 失败必须中止 evict，不能销毁唯一副本；
- timeline 有固定阶段和固定保留数量，读取返回副本。
- stop cause 必须先于 kill 原子记录，多个 stop 请求只接受第一个；
- `execution_start` 恰好对应一个携带 result 的 `execution_end`，输出 pipe 泄漏不能无限阻塞终态发布。
