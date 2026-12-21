# baremetal-vlan 设计

状态：待确认（2026-12-21）。确认后项目目录改名为 `network/baremetal-vlan/`，替代 `get_sw_info`。

## 一、目标与范围

查询并下发裸金属节点所连交换机口的 VLAN。交换机均为 Cumulus Linux 5.x（NVUE）。

- 查询：按节点经 LLDP 找到交换机口，显示每个口在内核里实际生效的 VLAN 模式和 VLAN，并给出判定。
- 下发：把指定节点的口统一设成指定的 access 或 trunk VLAN，两种方式：
  - `--print`：只打印命令，由人执行；
  - `--apply`：工具直接执行、apply，并验证生效。

不做：从 neutron 查预期 VLAN（VLAN 由人指定）、审计日志、trunk 的 native 参数、只显示异常行。

## 二、命令行

```
baremetal-vlan [-config <ini>] [-v] [-f <file>] [node...]                                    # 查询
baremetal-vlan -mode access -vlan 3301 --print [-f <file>] [node...]                         # 只打印命令
baremetal-vlan -mode trunk -vlan 3301-3305,3310 --apply [-yes] [-f <file>] [node...]         # 执行并 apply
```

| 参数 | 说明 |
|---|---|
| `node...` | 命令行指定节点，名字或 UUID，可多个 |
| `-f` | 节点列表文件，每行一个，忽略空行和 `#` 注释；可与命令行节点混用，合并后去重并保持首次出现顺序 |
| `-config` | 交换机配置，默认 `/etc/kolla/neutron-server/ml2_conf_genericswitch.ini`；help 只写 `switch config file`，不显示默认路径 |
| `-mode` / `-vlan` | 必须同时出现；access 只能一个 VLAN，trunk 可写 `3301-3305,3310`；范围 1～4094 |
| `--print` / `--apply` | 指定 `-mode` 时必须二选一，都不写或都写报错 |
| `-yes` | 仅 `--apply`，跳过 yes 确认 |
| `-v` | 附原始 `ifquery -c` 输出 |

参数写在节点名前；没有任何节点时打印用法退出。

## 三、查询

OpenStack 侧固定 2 次 CLI 调用，两条并发，与节点数无关：

- `openstack baremetal node list`：名字和 UUID 对应，找出不存在的节点；
- `openstack baremetal port list --long`：取回全部端口，在本地按节点过滤出 LLDP 的 `switch_info` 和 `port_id`。

交换机侧每台 1 个连接、2 条只读命令，不同交换机之间并发：

- `bridge -j vlan show`：内核实际 VLAN，也用来取 `br_default` 允许的 VLAN；
- `ifquery -c <该交换机上的全部口>`：配置与运行态比对。

输出：

```
NODE                                  SWITCH  PORT   MODE    VLAN   STATUS
0b05fe08-79fc-4fb4-851f-0d66b387c053  leaf-3  swp48  access  3301   OK
0b05fe08-79fc-4fb4-851f-0d66b387c053  leaf-4  swp48  access  3302   INCONSISTENT

1 nodes, 2 ports: 1 OK, 1 INCONSISTENT
```

- 一个口一行，按输入节点顺序；trunk 的 VLAN 列显示 `3301-3305,3310 native=1`。
- MODE 由内核 VLAN 推出：只有一个 VLAN 且为 PVID untagged 是 access；否则是 trunk（tagged 列表 + PVID 作为 native）；没有 VLAN 是 none。

| STATUS | 含义 |
|---|---|
| `OK` | 正常 |
| `INCONSISTENT` | 同一节点的几个口模式或 VLAN 不一致 |
| `NOT_APPLIED` | `ifquery -c` 有 `[fail]`，配置与运行态不一致 |
| `ERROR` | 节点不存在、找不到交换机配置、登录或查询失败；原因写 stderr |

## 四、批量下发提示

`--print` 和 `--apply` 开头都输出醒目说明，`-yes` 时也输出：

```
==================================================================
注意：本次对 12 个节点、24 个口统一下发 access 3301
      需要修改 3 个口，其余 20 个口已是 access 3301，不改动
      以下 1 个口无法处理，已跳过：<节点> <交换机> <口>（原因）
      不同 VLAN 的节点请分批执行
==================================================================
```

`--apply` 确认提示：`确认对以上 3 个口下发 access 3301？输入 yes 继续：`。

## 五、--print：只打印，不改任何东西

1. 只读查询，挑出与目标不一致的口；查询阶段已 `ERROR` 的口跳过并在说明里列出。
2. 校验目标 VLAN 都在对应交换机的 `br_default` 里，不在则整批报错，不输出命令。
3. 输出批量说明，然后按交换机输出可直接执行的命令：

```
# leaf-4 (192.0.2.71)
#   swp48: access 3302 -> access 3301   (node 0b05fe08-…)
ssh ironic@192.0.2.71
nv config diff        # 应无输出；有输出说明有他人未 apply 的改动，先停下
nv unset interface swp48 bridge domain br_default
nv set interface swp48 bridge domain br_default access 3301
nv config apply -y
# 验证
nv config diff
ifquery -c swp48
bridge vlan show dev swp48
```

4. 全部口已符合目标时只提示无需修改。执行完后用查询模式确认 STATUS 为 OK。

## 六、--apply：直接执行并 apply

1. 同 `--print` 的第 1、2 步，输出批量说明和计划（内容即 `--print` 的命令）。
2. 等待输入 `yes`，或 `-yes` 跳过。
3. 逐台交换机串行处理，每台只 apply 一次：
   1. `nv config diff` 必须为空；
   2. 对该交换机上要改的口依次 unset、set；
   3. `nv config apply -y`；
   4. 验证：`nv config diff` 为空、`ifquery -c` 全部 pass、内核 VLAN 与目标完全一致（access：只有该 VLAN 且为 PVID untagged；trunk：tagged 集合等于目标）。
4. 任一步出错按第八节处理并停止，不处理后续交换机。
5. 最后重新查询输出结果表，并把交换机归为：已修改且验证通过 / 未处理 / 失败或状态不确定。

## 七、安全约束

- 下发写法照搬 osaka NGS trunk 驱动（`mellanox_mlnxos_trunk.py`）：先 `nv unset interface P bridge domain br_default`，再 `nv set interface P bridge domain br_default access N` 或 `vlan LIST`；trunk 不设 native，继承 bridge 默认。
- 只改与目标不一致的口，已正确的口不碰。
- 远端命令白名单：`bridge vlan show`、`ifquery -c`、`nv config diff`、`nv config apply -y`、`nv config detach`、`nv set|unset interface <swpN> bridge domain br_default ...`。
- 端口名必须匹配 `swp<数字>[s<数字>]`；VLAN 解析成整数后由程序重新生成文本，不拼接用户输入。
- 每条远端命令在交换机侧包 `timeout`：apply 120 秒、ifquery 60 秒、其他 30 秒；本地截止时间再多 10 秒。原因：SSH 断开后远端 nv（Python）进程不会退出。
- 每台交换机同时最多 1 个连接，不挤占 NGS 会话（`ngs_max_connections = 3`）。
- 密码运行时从 ini 读取，只在进程内存，不打印；host key 严格按 known_hosts 校验，只协商已登记的 key 类型。
- 剩余风险：NGS 不知道本工具。在"检查 diff"与"apply"之间的几秒内若 NGS 恰好对同一交换机下发，两边改动会进同一次 apply；两边改的是各自的口，结果仍正确，窗口无法完全消除。

## 八、异常处理

### 原则

1. 出错先停、不猜：改配置的操作出错就停，不自动重试、不自动回滚。
2. 影响多大停多大：只读查询时一个节点或交换机出错不影响其他；下发出错不再处理后续交换机。
3. 不碰别人的改动：只有确认 pending 里全是本次改动时才 `nv config detach`。
4. 状态不确定要说出来：apply 超时或断开时用退出码 3 提示人工检查。
5. 报错写清哪台、哪步、什么原因和下一步建议；同一交换机的错误只报一次；报错里不出现密码。

### 启动阶段（还没连任何设备）

| 场景 | 处理 | 退出码 |
|---|---|---|
| 参数错误（`-mode`/`-vlan` 不成对、`--print`/`--apply` 都给或都不给、VLAN 非法、没有节点） | 打印原因和用法，不执行 | 2 |
| `-f` 文件或 ini 读不到 | 报错，提示路径或权限 | 1 |
| `~/.ssh/known_hosts` 不存在 | 报错 | 1 |
| OpenStack CLI 失败（未加载 OS_ 变量、认证失败、超时 60 秒） | 报错并附 CLI 的错误输出，提示先 source admin-openrc；整体退出 | 1 |

### 节点与配置查找（只影响对应行）

| 场景 | 结果 |
|---|---|
| 节点不存在 | 该节点一行 `ERROR`：`node X not found` |
| 网卡缺 LLDP 信息 | 跳过该网卡并告警；全部网卡都缺时节点 `ERROR` |
| LLDP 上报的交换机名不在 ini | 该口 `ERROR`：`switch X not found in config` |
| ini 中缺 ip/username/password 或 IP 非法 | 该交换机所有口 `ERROR`，指出缺的字段 |
| 端口名不符合格式 | 该口 `ERROR`：`invalid port name` |

### SSH 连接（一律不重试）

| 场景 | 处理 |
|---|---|
| 连接超时（10 秒）、拒绝、不可达 | 该交换机所有口 `ERROR`，建议检查网络或管理口 |
| host key 不在 known_hosts | 不连接，`ERROR`，给出人工核对 key 的命令，不自动添加 |
| host key 不匹配 | 不连接，`ERROR`，醒目提示可能被冒充或交换机重装 |
| 密码错误或认证失败 | 只尝试一次，`ERROR`，建议检查 ini 密码；不重试以免触发账号锁定 |
| 查询命令超时、中途断开 | 该交换机所有口 `ERROR`，说明哪条命令 |
| `bridge -j vlan show` 输出无法解析 | 该交换机所有口 `ERROR`，附原始输出前几行 |
| `ifquery -c` 输出里没有某个口 | 该口 `ERROR` |

### 下发预检查（还没改任何东西）

| 场景 | 处理 |
|---|---|
| 部分口查询阶段已 `ERROR` | 跳过这些口，其余照常；批量说明里列出被跳过的口；最终退出码 1 |
| 目标 VLAN 不在某交换机 `br_default` | 整批拒绝，列出哪台缺哪些 VLAN；退出码 1 |
| 全部口已符合目标 | 提示无需修改；退出码 0（有被跳过的口时为 1） |
| `--apply` 未输入 yes，或 stdin 非终端且无 `-yes` | 不执行；退出码 1 |

### --apply 执行阶段

| 场景 | 处理 | 退出码 |
|---|---|---|
| `nv config diff` 不为空 | 不碰该交换机、不 detach（不是本次改动），显示 diff，停止 | 1 |
| `nv config diff` 执行失败 | 停止 | 1 |
| `nv unset`/`nv set` 报错 | `nv config detach`（diff 事先为空，pending 只有本次改动），显示报错命令和输出，停止 | 1 |
| `nv config apply` 明确失败 | detach，查询这些口的当前状态并展示，停止 | 1 |
| apply 超时或 apply 中 SSH 断开 | 不 detach、不重试（交换机上 nvued 可能仍在 apply），停止，提示状态不确定并给出人工检查命令：`nv config diff`、`nv config history`、`ifquery -c` | 3 |
| apply 成功但验证不通过 | 该口标记 `FAILED`，停止；不自动回滚，打印该交换机的回滚命令（由改动前保存的状态生成） | 1 |
| `nv config detach` 失败 | 醒目报错：交换机 X 残留 pending 改动，需手动 `nv config detach` | 3 |
| 执行中 Ctrl-C | 当前交换机走完 set、apply、验证再停，不处理后续；再按一次强制退出，按状态不确定处理 | 1 或 3 |

### 退出码

| 退出码 | 含义 |
|---|---|
| 0 | 查询全部 OK；或下发全部验证通过；或无需修改 |
| 1 | 有 `ERROR`、`INCONSISTENT`、`NOT_APPLIED`、`FAILED`、跳过的口，或下发按规则停止 |
| 2 | 参数错误，未执行任何操作 |
| 3 | 有交换机状态不确定，需人工检查 |

## 九、代码结构

目录 `~/claude/devops/network/baremetal-vlan/`，Go 模块 `devops/network/baremetal-vlan`，二进制 `baremetal-vlan`。依赖只有 `golang.org/x/crypto/ssh`。

| 文件 | 职责 |
|---|---|
| `main.go` | 参数解析、合并节点列表，编排查询 / print / apply |
| `nodes.go` | 解析 `-f` 文件、去重（纯逻辑） |
| `openstack.go` | 2 次 CLI 调用取节点和端口，本地过滤 |
| `target.go` | `-mode`/`-vlan` 解析，VLAN 列表解析和格式化（纯逻辑） |
| `portstate.go` | 解析内核 VLAN 和 `ifquery -c`，判断是否符合目标（纯逻辑） |
| `report.go` | 状态判定、结果表、批量说明、计划、print 输出、回滚命令（纯逻辑） |
| `switchjob.go` | 按交换机分组、并发查询、单台交换机 apply 流程 |
| `remote.go` | SSH 登录、远端命令白名单 |
| `switchconf.go` | 读取 ini |

## 十、测试与交付

- 本地用模拟交换机（实现 `nv set/unset/diff/apply/detach`、`bridge vlan show`、`ifquery -c`）和模拟 `openstack` 命令测试：
  - 查询：四种 STATUS、节点不存在、缺 LLDP、交换机不在 ini；
  - 输入：`-f` 与命令行混用、注释、去重；OpenStack 只调用 2 次；
  - 下发：只改不一致的口、access 与 trunk 互转、跳过 `ERROR` 口、VLAN 不在 `br_default` 时拒绝、`--print` 不执行写命令、批量说明内容、参数互斥、`-yes`；
  - 故障注入：连接拒绝、密码错误、host key 不匹配、pending 不为空、`nv set` 报错、apply 失败、apply 超时、验证不一致、detach 失败。
- 通过 `gofmt`、`go vet`、`golangci-lint`、`go test -race`。
- 写完测完停下汇报；上传 sg-ctl01 和第一次真实 `--apply` 前单独确认。
- 上线顺序：查询结果与旧脚本对比 → `--print` 在一个口上人工执行，确认 NVUE 接受命令写法（特别是 trunk 的 VLAN 列表）→ 再使用 `--apply`。

## 附：设计依据（2026-12-21 只读调研）

- sg NGS 2.1.1 的 `mellanox_mlnxos` 驱动实际下发 `nv set interface {port} bridge domain br_default access {vlan}` + `nv conf apply -y`；osaka 的 trunk 驱动先 `nv unset interface {port} bridge domain br_default` 再 `nv set ... vlan {vlan}`。
- 交换机 Cumulus 5.8.0；`ironic` 账号同时被 NGS 使用，pending 区共用；`br_default` 的 `bridge-pvid 1`，`bridge-vids` 为固定列表。
- access 口在内核中显示为该 VLAN 的 `PVID, Egress Untagged`；`ifquery -c` 逐行给出 `[pass]`/`[fail]`。
- 交换机在 known_hosts 中只登记 ecdsa key。
- `nv` 是 Python CLI，`| head` 截断后不会退出，必须在远端包 `timeout`。
