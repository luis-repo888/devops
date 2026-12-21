# baremetal-vlan

查询裸金属节点所连交换机口的 VLAN 是否生效；发现不对时，按人工指定的 access / trunk VLAN 打印下发命令，或由工具直接下发、apply 并验证。交换机为 Cumulus Linux 5.x（NVUE）。替代 sg-ctl01 上的 `get_sw_info.sh`。完整设计见 [DESIGN.md](DESIGN.md)。

## 用法

在 sg-ctl01 上以 root 运行：需要已加载 `OS_` 变量，能读交换机 ini 和 `~/.ssh/known_hosts`。选项必须写在节点名前面。

```bash
# 查询：节点名或 UUID，可多个；-f 从文件读（每行一个，# 开头为注释），与命令行合并去重
baremetal-vlan gpu-1 gpu-2
baremetal-vlan -f nodes.txt
baremetal-vlan -v gpu-1                     # 附带 ifquery -c 原始输出

# 只打印命令，由人登录交换机执行
baremetal-vlan -mode access -vlan 3301 --print gpu-1
baremetal-vlan -mode trunk -vlan 3301-3305,3310 --print -f nodes.txt

# 工具直接下发：先列出计划，输入 yes 后执行；-yes 跳过确认
baremetal-vlan -mode access -vlan 3301 --apply gpu-1
```

交换机配置默认读 `/etc/kolla/neutron-server/ml2_conf_genericswitch.ini`，`-config` 可指定其他文件。

### 查询结果

```
NODE   SWITCH  PORT   MODE    VLAN                STATUS
gpu-1  leaf-3  swp48  access  3301                INCONSISTENT
gpu-1  leaf-4  swp48  trunk   3301-3303 native=1  INCONSISTENT

1 nodes, 2 ports: 2 INCONSISTENT
```

MODE / VLAN 取自交换机内核（`bridge -j vlan show`），不是配置文件。

| STATUS | 含义 |
|---|---|
| OK | 已生效，且同一节点各口一致 |
| INCONSISTENT | 同一节点各口的 VLAN 不同 |
| NOT_APPLIED | `ifquery -c` 报 `[fail]`：配置文件与运行态不一致 |
| FAILED | 下发后与目标不一致（仅 `--apply` 的结果表） |
| ERROR | 节点不存在、缺 LLDP、交换机不在 ini、登录或查询失败；原因在 stderr |

### 下发

- 一次只能指定一种目标（mode + VLAN），所有节点统一下发；输出开头的说明会写明本次统一下发的内容、要改几个口、跳过了哪些口。不同 VLAN 的节点请分批执行。
- 只改与目标不一致的口；ERROR 的口跳过不处理。目标 VLAN 不在 `br_default` 里时整批拒绝。
- 每台交换机改一次、apply 一次，逐台串行执行：
  1. `nv config diff` 必须为空，否则说明有别人未 apply 的改动，这台不动并停止；
  2. 每个口先 `nv unset ... bridge domain br_default`，再 `nv set ... access N` 或 `vlan LIST`；
  3. `nv config apply -y`；
  4. 验证：diff 为空、`ifquery -c` 全部 pass、内核 VLAN 与目标一致。
- 任一台出错就停，后面的交换机不动；不重试，不自动回滚。

| 情况 | 处理 | 退出码 |
|---|---|---|
| set/unset 报错、apply 明确失败 | `nv config detach` 丢弃本次 pending，停止 | 1 |
| apply 超时或连接断开 | 不 detach，提示人工检查 | 3 |
| 验证不通过 | 打印回滚命令（不执行），停止 | 1 |
| detach 失败 | 提示 pending 可能残留 | 3 |
| Ctrl-C | 当前交换机做完后停止；再按一次强制退出 | 3（强制时） |
| stdin 不是终端且没有 `-yes` | 不执行 | 1 |

结束时重新查询全部交换机，输出结果表和每台交换机的处理结果（已修改并验证通过 / 未处理 / 失败 / 状态不确定）。

退出码：0 全部正常；1 有问题；2 参数错误；3 状态不确定，需人工检查。

## 安全约束

- 密码运行时从 ini 读取，只在进程内存里，不经过命令行参数、环境变量和日志。
- 远端只执行白名单命令，全部用绝对路径并在交换机侧包 `timeout`（查询 30/60 秒、apply 120 秒），SSH 断开后不会留下残留进程。端口名必须匹配 `swp<数字>[s<数字>]`，VLAN 文本由解析后的整数重新生成。
- 打印给人的命令和工具实际执行的命令由同一组 nv 参数生成。
- 同一台交换机（按 ip:port 区分）只建 1 个 SSH 连接，不挤占 networking-generic-switch 的会话；查询时不同交换机并发。
- host key 严格按 `~/.ssh/known_hosts` 校验：未登记的拒绝连接并给出人工核对命令，不匹配的醒目告警。
- 密码错误不重试，避免触发交换机锁定。

## 构建与测试

```bash
gofmt -l . && go vet ./... && golangci-lint run ./...
GOOS=darwin CGO_ENABLED=1 go test -race ./...   # 本机 go env 默认 GOOS=linux，测试时要覆盖
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o build/baremetal-vlan .
```

测试用本地假交换机（SSH 服务端，模拟 nv / bridge / ifquery 并可注入故障）和假 openstack CLI，不连真实设备。

部署：拷到 sg-ctl01 后 `chmod 700`，属主 root。
