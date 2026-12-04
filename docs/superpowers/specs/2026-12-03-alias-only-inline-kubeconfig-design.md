# Alias-only Inline Kubeconfig 设计

- **日期：** 2026-12-03
- **状态：** 已并入 `2026-12-03-resource-lifecycle-design.md`，不单独实施
- **范围：** `--kubeconfig-json` 仅作为 alias 配置语法保留；普通命令不注册该参数

## 1. 背景

`--kubeconfig-json` 的价值不是支持 JSON 格式的 kubeconfig——标准
`--kubeconfig` 已能读取 JSON 文件——而是把完整 kubeconfig 内嵌到 alias YAML，
使一个 alias 配置可以自包含地描述连接所需的命令参数和集群凭据。

当前实现同时存在两条路径：

- `root.go` 的 `warp` 支持 inline JSON，但根命令没有注册对应 flag，普通命令实际返回
  `unknown flag`。
- alias 在重新执行子进程前，通过 `ParseArgs` 把 inline JSON 材料化为临时文件，再改写为
  `--kubeconfig=<path>`。
- `status --alias` 走另一条 Factory 构造路径，没有可靠复用 alias 的预处理语义。

继续把 inline JSON 修复成全局 CLI flag 会扩大参数优先级、临时文件、安全和测试维护面。
本设计保留明确的自包含 alias 场景，同时把它从普通命令面移除。

## 2. 目标

1. `--kubeconfig-json` 只在 alias YAML 的 `Flags` 中有效。
2. `kubevpn alias NAME` 和 `kubevpn status --alias NAME` 使用一致的解析、冲突检查及错误语义。
3. 只有需要把 kubeconfig 传给子进程的 `alias` 执行路径材料化文件。
4. `status --alias` 在当前进程内使用 kubeconfig bytes，不因查询创建临时文件。
5. inline 配置不得进入命令输出或日志，也不得静默回退到 ambient kubeconfig。
6. 保持 daemon RPC 的 `KubeconfigBytes`、`util.InitFactoryByBytes` 和 SSH bytes 流程不变。

## 3. 非目标

- 不为普通命令新增全局或 persistent `--kubeconfig-json`。
- 不修改 `ConnectRequest.KubeconfigBytes` 或 user/root daemon 的 kubeconfig 传输方式。
- 不改变 alias YAML 的 `Name`、`Description`、`Needs`、`Flags` 结构，不新增并列的
  `KubeconfigJSON` 字段。
- `--remote` 被默认本地配置路径遮蔽的问题由主设计统一修复，本 alias-only 文档不作为独立实施入口。
- 不在本变更中改造 connection、sync、disconnect 或日志资源的生命周期。
- 不改变 user daemon `quit` 清理临时 kubeconfig、root daemon 保留用户文件的所有权边界。

## 4. 对外契约

### 4.1 Alias 配置

保留现有写法：

```yaml
Name: dev
Flags:
  - connect
  - --kubeconfig-json={"apiVersion":"v1","kind":"Config", ...}
  - --namespace=default
```

该参数由 alias 预处理器消费，不会原样传给 Cobra 子命令。解析器同时接受
`--kubeconfig-json=<value>` 和 `--kubeconfig-json`, `<value>` 两个连续 YAML 数组元素；
后一种形式缺少 value 时返回无效参数错误。

### 4.2 普通命令

以下调用不受支持，并由 Cobra 返回未知参数错误：

```shell
kubevpn connect --kubeconfig-json='{...}'
kubevpn proxy deployment/web --kubeconfig-json='{...}'
kubevpn status --kubeconfig-json='{...}'
```

根 Factory 不再包含 inline JSON 转换逻辑。JSON 格式 kubeconfig 文件仍可通过标准
`--kubeconfig=<path>` 使用。

### 4.3 两条 alias 消费路径

- `kubevpn alias dev`：解析 inline JSON，材料化为子进程可读取的文件，并执行 alias 中的命令。
- `kubevpn status --alias dev`：解析同一份 inline JSON，在当前进程构造 Factory 并查询
  ConnectionID，不材料化临时文件。

两条路径必须共享同一个 alias 参数解析入口，不能分别维护不同的 JSON 提取和冲突规则。

## 5. 组件与数据流

### 5.1 收拢 alias 专用解析

将目前位于 `status.go` 的 `ParseArgs` / `parseKubeconfigJson` 职责收拢为 alias 专用的、
默认不导出的解析逻辑。其职责是：

1. 从 `Config.Flags` 中识别并提取 inline kubeconfig。
2. 校验 JSON/YAML kubeconfig 可由 `clientcmd.Load` 解析。
3. 检测重复 inline 参数以及 `--kubeconfig` 与 `--kubeconfig-json` 的冲突。
4. 返回 kubeconfig bytes 和移除 inline 参数后的参数副本，不修改调用方共享的配置对象。
5. 错误包含 alias 名称，但不包含完整 kubeconfig 内容。

根命令的 `warp` 只保留标准 `ConfigFlags` 行为；删除 `KubeconfigJson` 字段及对应临时文件转换。
没有调用者的全局 flag 注册辅助函数一并删除。

### 5.2 `alias` 执行路径

```text
alias YAML
  → 共享 alias 参数解析
  → kubeconfig bytes + 普通命令参数
  → ConvertToTempKubeconfigFile
  → 文件权限 0600
  → 子进程 argv 中加入 --kubeconfig=<path>
  → 执行子命令
```

临时文件只在 alias 执行时创建，因为子进程、容器挂载或 `KUBECONFIG` 消费者需要真实路径。
材料化沿用现有 `config.GetTempPath()` 下按 alias 名称区分的稳定路径，不在本次变更中引入新的
命名或并发覆盖策略。文件沿用现有 user-owned 生命周期，由 user daemon 的 `quit` 统一清理；
root daemon 不得删除。本设计不在子进程退出时立即删除文件，也不改变现有恢复和
`OriginKubeconfigPath` 语义。

打印 `Command` 时只允许出现材料化后的路径，不得出现原始 inline JSON。密码等其他敏感 flag 的
统一脱敏属于独立改进，但本变更不得扩大现有泄露面。

### 5.3 `status --alias` 查询路径

```text
alias YAML
  → 共享 alias 参数解析
  → kubeconfig bytes + namespace/manager-namespace/SSH 等普通参数
  → 如有 SSH jump，使用现有 bytes 流程建立隧道并改写 bytes
  → util.InitFactoryByBytes
  → 按 Connect 的规则解析 manager namespace（显式值优先，否则检测并回退 workload namespace）
  → 查询 manager namespace UID / ConnectionID
  → Status RPC 过滤
```

该路径不调用 `ConvertToTempKubeconfigFile`，不改变文件系统。查询失败时返回解析、SSH 或集群
访问错误，不读取用户默认 kubeconfig 作为后备。

## 6. 错误与安全语义

- 同一个 alias 同时出现 `--kubeconfig` 和 `--kubeconfig-json`：返回无效参数错误。
- 出现多个 inline kubeconfig：返回无效参数错误，不采用“第一个”或“最后一个”覆盖规则。
- inline kubeconfig 为空或 malformed：返回包含 alias 名称的解析错误。
- 不得因为 inline 配置错误而回退到 `--kubeconfig`、`KUBECONFIG` 或 ambient 默认路径。
- 错误文本、进度输出及 `Command` 输出不得包含证书、token、key 或完整 inline JSON。
- alias 材料化文件必须使用 `config.FileModePrivateFile`（0600）。
- `status --alias` 成功和失败路径都不得新增临时 kubeconfig 文件。

## 7. 文档更新

更新 `docs/39-config-alias.md`：

- 将能力描述为 **alias-only inline kubeconfig**。
- 删除“普通命令 persistent flag / PersistentPreRun”的描述。
- 分别记录 alias 执行的文件材料化和 status 查询的 in-memory 数据流。
- 明确冲突、错误、安全和临时文件所有权语义。

更新 `CmdAlias` 示例中关于“no file on disk”的歧义表述：alias 配置可以自包含，但执行子进程时
仍可能材料化临时文件。普通命令帮助不增加该参数。

## 8. 测试设计

测试不得使用 ambient kubeconfig 或真实集群；使用临时 HOME、显式 dummy 路径、`httptest`
API server 和真实 Factory/client-go 组件。

### 8.1 命令边界

1. 构造真实根命令，验证普通 `connect/proxy/status` 不注册 `--kubeconfig-json`。
2. 验证标准 `--kubeconfig` 行为保持不变。

### 8.2 Alias 执行生命周期

1. 从多文档 alias YAML 加载带 inline kubeconfig 的配置。
2. 经过真实 alias 预处理和测试 helper 子进程，验证子进程收到普通 `--kubeconfig=<path>`，
   而不是 inline JSON。
3. 验证材料化内容可加载、权限为 0600、输出不包含原始凭据。
4. 保留/扩展 quit 所有权测试：user quit 清理文件，root quit 不清理用户文件。

### 8.3 Status 查询生命周期

1. 使用 `httptest` 提供 namespace API，alias inline kubeconfig 指向该 server。
2. 执行真实 `status --alias` 的解析、Factory 初始化和 ConnectionID 查询链路。
3. 验证返回正确 ConnectionID，且查询前后临时目录没有新增文件。
4. 覆盖 manager namespace 与 workload namespace 不同的配置，确保 ConnectionID 使用 manager
   namespace UID，与 Connect 的键一致。
5. 注入 API/SSH/解析失败，验证错误传播且不读取默认 kubeconfig。

### 8.4 冲突与安全

覆盖重复 inline、inline 与路径冲突、空值、malformed JSON，以及错误和命令输出不包含敏感内容。
除单点解析断言外，至少一条测试必须贯穿 YAML 加载 → alias 解析 → Factory/子进程 → 查询或执行
的完整链路。

## 9. 影响文件

预计涉及：

- `cmd/kubevpn/cmds/root.go`：移除普通 Factory 的 inline JSON 路径。
- `cmd/kubevpn/cmds/alias.go`：alias 专用解析、材料化和执行接线。
- `cmd/kubevpn/cmds/status.go`：复用解析结果，切换为 in-memory Factory。
- `cmd/kubevpn/cmds/alias_test.go` 及必要的无集群集成测试。
- `docs/39-config-alias.md`。
- 本设计文档。

删除函数前需再次全局搜索调用者；`util.ConvertToTempKubeconfigFile` 仍有其他生产调用者，
不得因为移除根命令的 inline 分支而删除该共享工具。

## 10. 验收标准

- 自包含 alias YAML 能驱动 `alias` 和 `status --alias`。
- 普通命令没有 `--kubeconfig-json` 参数面。
- alias 执行创建的文件为 0600，status 查询不创建文件。
- 冲突与无效配置明确失败，无 ambient fallback，无敏感内容输出。
- daemon bytes 流程和既有标准 `--kubeconfig` 行为不变。
- `go build ./...`、受影响测试、`go vet ./pkg/...` 和 `make ut-compile` 通过。
