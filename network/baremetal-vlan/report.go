package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
)

// Status 是一个口的判定结果。
type Status string

const (
	StatusOK           Status = "OK"
	StatusInconsistent Status = "INCONSISTENT"
	StatusNotApplied   Status = "NOT_APPLIED"
	StatusFailed       Status = "FAILED"
	StatusError        Status = "ERROR"

	noticeRule = "=================================================================="
	emptyCell  = "-"
)

// 汇总行里各状态的输出顺序
var statusOrder = []Status{StatusOK, StatusInconsistent, StatusNotApplied, StatusFailed, StatusError}

// PortRow 是结果表里的一行；节点级错误时 Switch 和 Port 为空。
type PortRow struct {
	Node        string
	Switch      string
	Port        string
	Cred        SwitchCred
	Observation PortObservation
	Status      Status
	Problem     error
}

// PortChange 是一个要修改的口。
type PortChange struct {
	Node    string
	Switch  string
	Port    string
	Current PortState
}

// SwitchPlan 是一台交换机上要做的修改。
type SwitchPlan struct {
	Cred    SwitchCred
	Names   []string
	Changes []PortChange
}

// Plan 是一次下发的完整计划。
type Plan struct {
	Target    Target
	NodeCount int
	PortCount int
	Unchanged int
	Skipped   []PortRow
	Switches  []SwitchPlan
}

// ChangeCount 返回要修改的口数。
func (plan Plan) ChangeCount() int {
	count := 0
	for _, switchPlan := range plan.Switches {
		count += len(switchPlan.Changes)
	}

	return count
}

// describeState 返回 access 3301 / trunk 3301-3305 native=1 / none 形式。
func describeState(state PortState) string {
	if state.Mode == ModeNone {
		return string(ModeNone)
	}

	return string(state.Mode) + " " + state.Describe()
}

// switchLabel 返回报错里用的交换机标识。
func switchLabel(name string, cred SwitchCred) string {
	return fmt.Sprintf("switch %s (%s)", name, cred.Address())
}

// judgePort 判定一个口的状态；有 target 时与目标比较，否则只看配置与运行态是否一致。
func judgePort(observation PortObservation, target *Target) Status {
	if target != nil && !matchesTarget(observation.State, *target) {
		return StatusFailed
	}
	if observation.HasCheckFail {
		return StatusNotApplied
	}

	return StatusOK
}

// buildLinkRow 组装一条链路的结果行。
func buildLinkRow(node string, link Link, creds map[string]SwitchCred, snapshots map[string]SwitchSnapshot, target *Target) PortRow {
	row := PortRow{Node: node, Switch: link.Switch, Port: link.Port, Status: StatusError}

	if err := linkProblem(link, creds); err != nil {
		row.Problem = fmt.Errorf("switch %s port %s: %w", link.Switch, link.Port, err)
		return row
	}
	row.Cred = creds[link.Switch]
	label := switchLabel(link.Switch, row.Cred)

	snapshot, isQueried := snapshots[row.Cred.Address()]
	if !isQueried {
		row.Problem = fmt.Errorf("%s: not queried", label)
		return row
	}
	if snapshot.Err != nil {
		row.Problem = fmt.Errorf("%s: %w", label, snapshot.Err)
		return row
	}

	observation, isFound := snapshot.Ports[link.Port]
	if !isFound {
		row.Problem = fmt.Errorf("%s port %s: no result", label, link.Port)
		return row
	}
	row.Observation = observation
	if observation.Err != nil {
		row.Problem = fmt.Errorf("%s port %s: %w", label, link.Port, observation.Err)
		return row
	}

	row.Status = judgePort(observation, target)
	return row
}

// markInconsistent 把同一节点里配置与其他口不同的 OK 行标为 INCONSISTENT。
func markInconsistent(rows []PortRow) {
	var states []PortState
	for _, row := range rows {
		if row.Status != StatusError {
			states = append(states, row.Observation.State)
		}
	}

	// 少于两个可比较的口（例如其余口都查询失败）时谈不上是否一致
	if len(states) < 2 {
		return
	}

	isConsistent := true
	for _, state := range states {
		if !state.Equal(states[0]) {
			isConsistent = false
			break
		}
	}
	if isConsistent {
		return
	}

	for i := range rows {
		if rows[i].Status == StatusOK {
			rows[i].Status = StatusInconsistent
		}
	}
}

// buildRows 组装结果行并判定状态；target 为 nil 时检查同一节点各口是否一致。
func buildRows(queries []NodeQuery, creds map[string]SwitchCred, snapshots map[string]SwitchSnapshot, target *Target) []PortRow {
	var rows []PortRow

	for _, query := range queries {
		if query.Err != nil {
			rows = append(rows, PortRow{Node: query.Input, Status: StatusError, Problem: query.Err})
			continue
		}

		var nodeRows []PortRow
		for _, link := range query.Links {
			nodeRows = append(nodeRows, buildLinkRow(query.Input, link, creds, snapshots, target))
		}
		if target == nil {
			markInconsistent(nodeRows)
		}
		rows = append(rows, nodeRows...)
	}

	return rows
}

// formatSummary 输出汇总行。
func formatSummary(rows []PortRow, nodeCount int) string {
	portCount := 0
	countByStatus := make(map[Status]int)
	for _, row := range rows {
		if row.Port != "" {
			portCount++
		}
		countByStatus[row.Status]++
	}

	var parts []string
	for _, status := range statusOrder {
		if countByStatus[status] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", countByStatus[status], status))
		}
	}

	return fmt.Sprintf("%d nodes, %d ports: %s\n", nodeCount, portCount, strings.Join(parts, ", "))
}

// cellOrEmpty 空字段在表格里显示为横线。
func cellOrEmpty(text string) string {
	if text == "" {
		return emptyCell
	}

	return text
}

// formatTable 输出结果表和汇总行。
func formatTable(rows []PortRow, nodeCount int, isVerbose bool) string {
	var output strings.Builder

	table := tabwriter.NewWriter(&output, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "NODE\tSWITCH\tPORT\tMODE\tVLAN\tSTATUS")
	for _, row := range rows {
		mode, vlan := emptyCell, emptyCell
		if row.Status != StatusError {
			mode = string(row.Observation.State.Mode)
			vlan = row.Observation.State.Describe()
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n",
			row.Node, cellOrEmpty(row.Switch), cellOrEmpty(row.Port), mode, vlan, row.Status)
	}
	if err := table.Flush(); err != nil {
		fmt.Fprintf(&output, "format table: %v\n", err)
	}

	output.WriteString("\n" + formatSummary(rows, nodeCount))

	if isVerbose {
		for _, row := range rows {
			if row.Observation.RawCheck == "" {
				continue
			}
			fmt.Fprintf(&output, "\n# %s %s %s\n%s\n", row.Node, row.Switch, row.Port, row.Observation.RawCheck)
		}
	}

	return output.String()
}

// collectProblems 汇总各行的错误，同一错误只保留一次，例如同一台交换机登录失败。
func collectProblems(rows []PortRow) []string {
	var problems []string

	for _, row := range rows {
		if row.Problem == nil {
			continue
		}
		message := row.Problem.Error()
		if !slices.Contains(problems, message) {
			problems = append(problems, message)
		}
	}

	return problems
}

// checkBridgeVLANs 检查目标 VLAN 都在各台交换机的 br_default 里。
func checkBridgeVLANs(switches []SwitchPlan, snapshots map[string]SwitchSnapshot, target Target) error {
	var problems []string

	for _, switchPlan := range switches {
		label := switchLabel(strings.Join(switchPlan.Names, ","), switchPlan.Cred)
		allowed := snapshots[switchPlan.Cred.Address()].BridgeVLANs
		if len(allowed) == 0 {
			problems = append(problems, fmt.Sprintf("%s: cannot read %s VLANs", label, bridgeName))
			continue
		}

		var missing []int
		for _, vlan := range target.VLANs {
			if !slices.Contains(allowed, vlan) {
				missing = append(missing, vlan)
			}
		}
		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("%s: VLAN %s not in %s", label, formatVLANList(missing), bridgeName))
		}
	}

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}

	return nil
}

// buildPlan 挑出要修改的口并按交换机分组；目标 VLAN 不在 br_default 时返回错误。
// rows 须按同一 target 判定过；ERROR 行跳过，其余与目标不一致的口都要改。
func buildPlan(rows []PortRow, snapshots map[string]SwitchSnapshot, target Target, nodeCount int) (Plan, error) {
	plan := Plan{Target: target, NodeCount: nodeCount}
	switchIndexByAddress := make(map[string]int)

	for _, row := range rows {
		if row.Port != "" {
			plan.PortCount++
		}
		if row.Status == StatusError {
			plan.Skipped = append(plan.Skipped, row)
			continue
		}
		if matchesTarget(row.Observation.State, target) {
			plan.Unchanged++
			continue
		}

		address := row.Cred.Address()
		index, exists := switchIndexByAddress[address]
		if !exists {
			plan.Switches = append(plan.Switches, SwitchPlan{Cred: row.Cred})
			index = len(plan.Switches) - 1
			switchIndexByAddress[address] = index
		}

		switchPlan := &plan.Switches[index]
		if !slices.Contains(switchPlan.Names, row.Switch) {
			switchPlan.Names = append(switchPlan.Names, row.Switch)
		}
		switchPlan.Changes = append(switchPlan.Changes, PortChange{
			Node: row.Node, Switch: row.Switch, Port: row.Port, Current: row.Observation.State,
		})
	}

	if err := checkBridgeVLANs(plan.Switches, snapshots, target); err != nil {
		return Plan{}, err
	}

	return plan, nil
}

// formatNotice 输出批量下发的醒目说明。
func formatNotice(plan Plan) string {
	var notice strings.Builder
	target := plan.Target.String()

	notice.WriteString(noticeRule + "\n")
	fmt.Fprintf(&notice, "注意：本次对 %d 个节点、%d 个口统一下发 %s\n", plan.NodeCount, plan.PortCount, target)
	fmt.Fprintf(&notice, "      需要修改 %d 个口，其余 %d 个口已是 %s，不改动\n", plan.ChangeCount(), plan.Unchanged, target)
	if len(plan.Skipped) > 0 {
		fmt.Fprintf(&notice, "      以下 %d 项无法处理，已跳过：\n", len(plan.Skipped))
		for _, row := range plan.Skipped {
			fmt.Fprintf(&notice, "        %s %s %s: %v\n", row.Node, cellOrEmpty(row.Switch), cellOrEmpty(row.Port), row.Problem)
		}
	}
	notice.WriteString("      不同 VLAN 的节点请分批执行\n")
	notice.WriteString(noticeRule + "\n")

	return notice.String()
}

// sshHint 返回人工登录交换机的命令。
func sshHint(cred SwitchCred) string {
	if cred.Port == defaultSSHPort {
		return fmt.Sprintf("ssh %s@%s", cred.Username, cred.IP)
	}

	return fmt.Sprintf("ssh -p %s %s@%s", cred.Port, cred.Username, cred.IP)
}

// changedPorts 返回一台交换机上要改的口。
func changedPorts(switchPlan SwitchPlan) []string {
	var ports []string
	for _, change := range switchPlan.Changes {
		ports = append(ports, change.Port)
	}

	return ports
}

// formatSwitchCommands 输出一台交换机的下发和验证命令。
func formatSwitchCommands(switchPlan SwitchPlan, target Target) string {
	var commands strings.Builder

	fmt.Fprintf(&commands, "# %s (%s)\n", strings.Join(switchPlan.Names, ", "), switchPlan.Cred.IP)
	for _, change := range switchPlan.Changes {
		fmt.Fprintf(&commands, "#   %s: %s -> %s   (node %s)\n", change.Port, describeState(change.Current), target, change.Node)
	}
	commands.WriteString(sshHint(switchPlan.Cred) + "\n")
	commands.WriteString(humanNvCommand(nvConfigArgs("diff")) + "        # 应无输出；有输出说明有他人未 apply 的改动，先停下\n")
	for _, change := range switchPlan.Changes {
		commands.WriteString(humanNvCommand(nvUnsetArgs(change.Port)) + "\n")
		commands.WriteString(humanNvCommand(nvSetArgs(change.Port, target)) + "\n")
	}
	commands.WriteString(humanNvCommand(nvConfigArgs("apply", "-y")) + "\n")
	commands.WriteString("# 验证\n")
	commands.WriteString(humanNvCommand(nvConfigArgs("diff")) + "\n")
	commands.WriteString("ifquery -c " + strings.Join(changedPorts(switchPlan), " ") + "\n")
	for _, port := range changedPorts(switchPlan) {
		commands.WriteString("bridge vlan show dev " + port + "\n")
	}

	return commands.String()
}

// formatCommands 按交换机输出可直接执行的命令。
func formatCommands(plan Plan) string {
	var sections []string
	for _, switchPlan := range plan.Switches {
		sections = append(sections, formatSwitchCommands(switchPlan, plan.Target))
	}

	return strings.Join(sections, "\n")
}

// formatRollback 输出一台交换机恢复到改动前状态的命令。
// trunk 原来的 native 若不是继承来的，回滚后会变成继承 bridge 默认值，需人工确认。
func formatRollback(switchPlan SwitchPlan) string {
	var commands strings.Builder

	fmt.Fprintf(&commands, "# rollback %s (%s)\n", strings.Join(switchPlan.Names, ", "), switchPlan.Cred.IP)
	commands.WriteString(sshHint(switchPlan.Cred) + "\n")
	for _, change := range switchPlan.Changes {
		commands.WriteString(humanNvCommand(nvUnsetArgs(change.Port)) + "\n")
		previous := change.Current
		if previous.Mode == ModeNone || len(previous.VLANs) == 0 {
			continue
		}
		commands.WriteString(humanNvCommand(nvSetArgs(change.Port, Target{Mode: previous.Mode, VLANs: previous.VLANs})) + "\n")
	}
	commands.WriteString(humanNvCommand(nvConfigArgs("apply", "-y")) + "\n")

	return commands.String()
}
