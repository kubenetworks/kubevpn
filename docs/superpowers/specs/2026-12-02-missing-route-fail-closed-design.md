# 无路由 InterIP 的失败关闭与主动错误响应设计

- **日期：** 2026-12-02
- **状态：** 已批准
- **范围：** traffic-manager 对无路由 KubeVPN interIP 的处理
- **基础版本：** 问题在 v2.12.1 上出现；当前代码仍保留相同行为

## 1. 背景与调查结论

用户 A 通过 interIP 访问用户 B。B 的本地 kubevpn 进程消失、租约从 ConfigMap 释放后，A 仍能 ping 通 B 原来的 IPv4 interIP `198.18.0.3`，并曾观察到 SSH 登录到了错误的机器。A 的 interIP 是 `198.18.0.2`，不是 `.3`。

### 1.1 已复现的路由原因

v2.12.1 的 server 数据路径在目标地址没有注册路由时，仍可能把包注入**源客户端对应的 server 端 gVisor stack**：

1. server 从数据包源地址学习 A 的路由；
2. 目标 B 没有路由，因此 direct-route 分支不成立；
3. 非 cluster 目标继续进入 `getOrCreateClientStack(src)`；
4. 该 stack 开启 promiscuous mode 和 spoofing；
5. stack 冒充不存在的 B 地址，向 A 返回 ICMP echo reply。

现有 `TestInterClient_ICMP_ServerAnswersWhenPeerRouteMissing` 明确要求并验证了这个代答行为。2026-12-02 在当前代码上实际运行该集成测试，测试通过，证明问题仍可复现。

历史 SSH 会话现在无法复现。本设计不声称已经还原当时每一个 TCP 包，也不把“登录到 A”包装成已由测试证明的事实；需要消除的代码路径是：**无路由流量可以进入 promiscuous/spoofing stack，并得到看似来自目标地址的响应。**

### 1.2 进程消失不是本次要修改的产品缺陷

B 的日志和 Claude Code 工具调用记录给出了完整的外部操作链：

- 20:54:13，另一个并行 Claude Code 会话构建版本为 v2.12.1 的二进制并执行 `kubevpn uninstall`；
- 20:54:27，该命令触发 user/root daemon 版本协商，root daemon 因版本不匹配收到 `Quit`，随后正常停止 TUN routines；
- root daemon 自动重启时，sudo 因没有交互终端而认证失败；
- 20:55:07，同一个并行会话执行 `kill -KILL 15264`，其中 `15264` 正是 user daemon 的 PID。

因此 roamgate 断连和 kubevpn 进程全部消失不是由 Markdown 特殊字符触发的 panic。本设计不修改 daemon 升级、退出、roamgate 或 Claude Code。

## 2. 目标

1. 已释放或当前没有注册路由的 interIP 必须失败关闭。
2. 无路由目标的 ICMP、TCP、UDP 和其他 IP 协议都不能进入源客户端的 server 端 gVisor stack。
3. 在适用且未被限流时，由真正的 VPN gateway 返回 ICMP Destination Unreachable，使调用方尽快失败。
4. 错误响应不得冒充已释放或不存在的目的地址。
5. 已注册 client 的正常 ping、TCP、UDP、重连和租约释放后的再次上线保持可用。
6. 真正的 VPN gateway heartbeat、集群 Pod/Service 流量和现有控制帧行为保持不变。

## 3. 非目标

- 不修改 CLI 参数、命令行为、wire protocol、protobuf 或 DHCP 租约格式。
- 不修改 daemon 自动升级、主动 `Quit` 或 privilege escalation。
- 不实现隧道连接与 OwnerID/DHCP 租约的协议级绑定。
- 不全局关闭 gVisor promiscuous/spoofing；正常 cluster 和 client-local forwarder 仍依赖它。
- 不保证历史上无法复现的 SSH 会话的每一条具体转发路径已经得到解释。
- 不用 `known_hosts` 删除或 `StrictHostKeyChecking=no` 作为验证手段。

## 4. 方案选择

采用**失败关闭 + 主动错误响应**：

- 无路由 interIP 的原包一律丢弃；
- 对适合响应的包，额外生成 gateway 发出的 ICMP unreachable；
- 使用共享限流器限制错误通知开销。

相比只静默丢弃，主动错误响应可让 TCP/SSH 更快得到 no-route/host-unreachable 类错误。相比把隧道连接绑定到 DHCP/OwnerID，本方案不改变连接握手、路由学习协议或多用户兼容边界。

主动错误通知不是可靠传输承诺：限流、取消或写入失败时，调用方仍可能只观察到超时；安全保证始终是原包不会被错误转发或代答。

## 5. 组件与所有权

### 5.1 `missingRouteResponder`

新增未导出的 `missingRouteResponder`，由 `peerRegistry` 持有，并随 `NewRouter()` 初始化。所有 listener 和 `gvisorTCPHandler` 共享同一个实例。

职责：

1. 判断原始包是否适合生成错误通知；
2. 构造 IPv4/ICMP 或 IPv6/ICMPv6 unreachable；
3. 执行 traffic-manager 全局错误响应限流；
4. 把响应写回收包时的同一条数据连接。

它不是 per-client stack，不持有路由表，不启动 goroutine，也不拥有连接生命周期。生产路径必须初始化 responder；若精简测试 fixture 将其留为 nil，则只执行失败关闭和原包释放，不生成错误通知。

### 5.2 限流

使用 `golang.org/x/time/rate` 的 token bucket：

- 速率：每个 traffic-manager 全局 **32 个响应/秒**；
- 初始及最大 burst：**32**；
- IPv4 与 IPv6 共用同一额度；
- 不按目标地址创建 map 或定时器，避免无路由目标集合导致状态增长。

`golang.org/x/time/rate` 已在模块依赖图中；生产导入后，`go.mod` 应把它列为直接依赖。测试可以通过 responder 内部的 `allow()` seam 注入确定性结果，不依赖睡眠。

限流器锁不能包围 route/member 锁或 socket I/O。限流只抑制错误通知，绝不能改变原包的失败关闭行为。

## 6. 数据流与控制顺序

`dispatchServerDataPacket` 保留现有解析、预算和路由注册顺序：

```text
解析 src/dst
  → 现有 business-budget admission
  → 注册 src 对应的 data route
  → 检查 dst route
      ├─ hub-owned/reserved destination：保留现有保护逻辑
      ├─ 有注册路由：按现有 direct-route 转发
      ├─ 非 KubeVPN interIP 池：保留现有 cluster/gVisor/TUN 路径
      ├─ 真正的 VPN gateway：保留现有 heartbeat/echo 路径
      └─ interIP 池内且无路由：
           1. 按目标地址记录 route_missing
           2. 在释放原包前构造独立的 gateway → src ICMP unreachable，并复制所需内容
           3. 响应标记为 packetTypeToTUN
           4. 释放原包
           5. 经限流后写入收到原包的同一条 conn
           6. 不进入任何 client gVisor stack
```

直接路由写入后仍需保留现有的并发路由消失处理；本设计不把一次 `hasRoute` 检查描述为后续写操作的永久保证。

### 6.1 地址和错误类型

| 原始包 | 响应源地址 | 响应目的地址 | 错误 |
|---|---|---|---|
| IPv4 | `config.RouterIP` | 原始 `src` | ICMP Destination Unreachable, Host Unreachable (`type=3, code=1`) |
| IPv6 | `config.RouterIP6` | 原始 `src` | ICMPv6 Destination Unreachable, Address Unreachable (`type=1, code=3`) |

响应源必须是 gateway，不能是原始目标 interIP。`packetTypeToTUN` 让客户端操作系统处理错误，而不是把错误注入 client-local/inter-client gVisor stack。

### 6.2 引用原始包

- IPv4 unreachable 引用完整原始 IP header，以及原始 payload 中实际存在的前 8 字节；短于 8 字节时复制实际长度。
- IPv6 unreachable 按 RFC 4443 引用原始包，完整错误包不超过 IPv6 minimum MTU **1280 字节**。
- 构造响应时复制引用内容；不能引用即将释放并归还 pool 的原包存储。
- 响应使用正确的 IPv4/ICMP、IPv6/ICMPv6 checksum；IPv6 checksum 使用 gateway 和原始源地址构成 pseudo-header。

### 6.3 不生成响应的情况

以下情况仍记录并丢弃原包，但不生成 unreachable：

- 原始 `src` 不属于同地址族的 KubeVPN interIP 池，或不是有效单播地址；
- 原始包是 ICMP/ICMPv6 error，而不是 echo request；
- 原始包是非首片分片；
- 原始包包含未能由当前有界解析器完整识别的 IPv6 extension-header chain；宁可 drop-only，也不能误判 ICMP error 后形成响应循环；
- responder 被限流；
- context 已取消。

普通 TCP、UDP、可直接识别的 ICMP/ICMPv6 echo request，以及其他可安全响应的 IP 协议可以生成 unreachable。无法安全识别时始终退化为只丢弃，不影响失败关闭保证。

## 7. 写入、错误与 packet 生命周期

1. **原包只释放一次。** 无路由分支无论是否发送响应，都不会再把原包交给 gVisor、bridge 或另一个 route。
2. **响应是独立 packet。** 使用现有 pool 和 `packetTypeToTUN`，设置独立保存的 `src`/`dst`。
3. **复用现有写入契约。** `writeRoutePacket` 管理 writer 引用；调用方最终释放自己的引用。取消、失败和最终 drain 都不能泄漏引用。
4. **响应只回到入方向 conn。** 不重新查询源路由，避免查询后源路由变化把响应交给另一个连接。
5. **失败不重放。** 响应写入失败按现有 route-write 分类记录；不切换到其他连接，不重放已经部分写入的 frame。
6. **内部构造错误不是致命错误。** 当前原包仍被释放，连接读循环继续；使用现有日志限流能力，避免逐包刷日志。
7. **业务预算边界不变。** 原包沿用当前 charge → final release/refund。gateway 的限流错误通知不附加 business-packet charge；预算已经在无路由 guard 前拒绝的包不会再触发错误通知。
8. **诊断归因稳定。** 原始丢弃按原始目标计入 `route_missing`；响应写入失败按源客户端归因。限流 suppressed 的通知不改变原始丢包计数。

## 8. 兼容性边界

### 必须保持不变

- 已注册 interIP 的 direct-route，以及 same-IP reconnect 后的 newest-connection 选择；
- VPN gateway 的 registration echo 和独立 control-slot heartbeat；
- cluster CIDR、Service/Pod 流量和 hub-owned/reserved 地址保护；
- client-local/inter-client stack 对合法 proxied pod/ClusterIP 流量的 localhost 转发；
- control frame、business budget、per-client dispatch queue 和 packet framing；
- 现有 CLI、RPC、DHCP、路由学习和错误码。

### 明确改变

- 删除“无路由 interIP 可由源客户端的 server 端 gVisor stack 代答”的行为；
- 对应的旧测试必须改为断言 gateway unreachable，而不是继续要求 spoofed echo reply；
- 无路由 TCP 不再获得来自目标 interIP 的 SYN-ACK；其失败可能表现为 gateway ICMP 错误，也可能在限流后表现为超时。

## 9. 集成测试

复用 `inter_client_icmp_e2e_test.go` 的真实 client transport、loopback TCP、server Router 和 gVisor 组件。测试不需要 kubeconfig，不使用真实集群，也不添加 `integration` build tag。必要的纯函数 checksum/切片边界测试只能作为补充，不能替代下列多组件故事。

### 9.1 无路由多协议故事

分别覆盖 IPv4 和 IPv6：

1. 只连接并注册 A，B 从未注册；
2. A 发送 ICMP/ICMPv6 echo request；
3. 断言收到 gateway → A 的合法 unreachable，校验 type/code、checksum、引用地址和原始传输头；
4. 断言没有来自 B 地址的 echo reply；
5. A 发送 TCP SYN 和 UDP 包；
6. 断言收到对应 gateway unreachable，且没有来自 B 地址的 SYN-ACK；
7. A 的原连接仍能处理后续正常流量。

先将现有 `TestInterClient_ICMP_ServerAnswersWhenPeerRouteMissing` 改为上述验收语义并重命名；在生产修改前运行，预期因仍收到 spoofed echo reply 而失败。随后再修改生产代码使测试通过。

### 9.2 上线、离线、再上线

在同一真实组件环境中：

1. A、B 注册，验证正常 inter-client ping 和 TCP；
2. B 断开并等待 server 删除其 route；
3. A 再发 ping/TCP，验证只能得到 gateway unreachable，不能得到 B 的代答；
4. B 重新注册，验证正常转发恢复；
5. 关闭并 join 所有组件，验证 packet、budget 和 writer 状态归零。

### 9.3 限流和共享所有权

- 通过同一 Router 创建多个 listener/handler，证明它们共享 responder 额度；
- 注入确定性的 limiter 结果，覆盖允许和 suppressed 两种路径；
- 突发流量下所有原包都计入 `route_missing`，只有获准的响应进入入方向 conn；
- 没有响应进入任何 client gVisor stack；
- 不创建按目标地址增长的状态。

### 9.4 写入失败和关闭

使用现有 gated/failing connection、context cancellation 和 packet-ownership fixture：

- 响应写入失败不终止其他流量，不重放部分 frame；
- 取消和 shutdown 后，原包、响应包及队列引用全部释放；
- resource account 在 final release 后归零；
- 不出现 double release、panic 或 goroutine 卡住。

### 9.5 回归范围

至少运行相关 inter-client、registration、heartbeat、route lifetime、route guard、control reply、packet ownership、fault injection 和 resource-budget 测试，随后执行完整验证循环。

## 10. 真实环境验收

A 可用时执行双机验收：

1. A、B 正常连接并记录各自 interIP，验证 A→B ping/TCP/SSH；
2. B 离线并确认 server route 删除；租约释放可作为额外状态检查，但不能代替 route 删除；
3. A 再访问 B 旧地址：ping 不得收到 B 的 echo reply，TCP/SSH 应尽快得到 no-route/host-unreachable 类错误；
4. SSH 保持 `StrictHostKeyChecking=yes`，不得通过删除 `known_hosts` 让错误机器冒充目标；
5. B 重连后，验证正常访问恢复。

如果没有可用双机或真实集群，必须明确报告该验收未执行，不能用内存集成测试冒充真实操作系统结果。

## 11. 文件范围

- **新建 `pkg/tunnel/missing_route.go`**：responder、协议构造、资格判断和共享限流。
- **修改 `pkg/tunnel/server_runtime.go` / `peers.go`**：service 级 responder 所有权和初始化。
- **修改 `pkg/tunnel/server_endpoint.go`**：无路由 interIP guard 和响应调用。
- **修改 `pkg/tunnel/inter_client_icmp_e2e_test.go`**：替换旧的代答验收并增加离线/重连故事。
- **新建 `pkg/tunnel/missing_route_integration_test.go`**：多协议、限流、写入失败和关闭场景。
- **修改 `go.mod`**（如工具未自动处理）：将已存在的 `golang.org/x/time/rate` 标为直接依赖。
- **修改 `docs/18-gvisor-network-stack.md`**：记录无路由 interIP 的失败关闭、gateway 错误通知和所有权。
- **修改 `docs/48-shared-server-gvisor-stack.md`**：明确 per-client stack 不再接收无路由 interIP 流量。

不修改 `cmd/`、`pkg/daemon/rpc/*.pb.go` 或 daemon 生命周期实现。

## 12. 验证与提交

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
make ut-no-cluster
```

真实集群可用时切换至仓库记录的远程测试 context 后运行 `make ut`。如修改路径需要真实 TUN 验证，再按权限要求运行 `make ut-tun`；未运行时明确说明。

生产修复、集成测试、协议行为文档和直接依赖调整属于同一个逻辑变更，应放在同一个提交中。不得混入 daemon 生命周期、roamgate 或其他重构。
