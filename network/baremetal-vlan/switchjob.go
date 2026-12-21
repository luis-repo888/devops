package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// 报错里附带远端输出时最多保留的行数
const outputPreviewLines = 20

// SwitchJob 是对一台物理交换机（按 ip:port 区分）的一次查询。
type SwitchJob struct {
	Cred  SwitchCred
	Names []string
	Ports []string
}

// PortObservation 是一个口的查询结果。
type PortObservation struct {
	State        PortState
	RawCheck     string
	HasCheckFail bool
	Err          error
}

// SwitchSnapshot 是一台交换机的查询结果。
type SwitchSnapshot struct {
	Ports       map[string]PortObservation
	BridgeVLANs []int
	Err         error
}

// ApplyOutcome 是一台交换机下发的结果。
type ApplyOutcome int

const (
	// ApplySucceeded 表示已 apply 且验证通过。
	ApplySucceeded ApplyOutcome = iota
	// ApplyFailed 表示失败且交换机上没有留下本次的 pending 改动。
	ApplyFailed
	// ApplyUncertain 表示 apply 是否生效、pending 是否残留都不确定，需要人工检查。
	ApplyUncertain
)

// ApplyResult 是一台交换机下发的结果。
type ApplyResult struct {
	Outcome ApplyOutcome
	Err     error
	// IsApplied 表示 apply 命令可能已经生效，需要时给出回滚命令
	IsApplied bool
}

// switchSession 是一台交换机上已登录的连接。
type switchSession struct {
	client *ssh.Client
	conn   net.Conn
	label  string
}

// previewOutput 截取远端输出的前几行，放进报错里。
func previewOutput(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) > outputPreviewLines {
		lines = append(lines[:outputPreviewLines], "...")
	}

	return strings.Join(lines, "\n")
}

// validateCred 检查一台交换机的登录信息是否完整可用。
func validateCred(cred SwitchCred) error {
	if net.ParseIP(cred.IP) == nil {
		return fmt.Errorf("invalid ip %q in switch config", cred.IP)
	}
	if portNumber, err := strconv.Atoi(cred.Port); err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("invalid ssh port %q in switch config", cred.Port)
	}
	if cred.Username == "" {
		return errors.New("missing username in switch config")
	}
	if cred.Password == "" {
		return errors.New("missing password in switch config")
	}

	return nil
}

// linkProblem 检查一条链路能否查询：交换机在配置里、登录信息完整、端口名合法。
func linkProblem(link Link, creds map[string]SwitchCred) error {
	cred, isFound := creds[link.Switch]
	if !isFound {
		return errors.New("switch not found in switch config")
	}
	if err := validateCred(cred); err != nil {
		return err
	}

	return validatePort(link.Port)
}

// groupBySwitch 把所有节点的有效链路按交换机地址合并，保证每台物理交换机只连一次。
// 按地址而不是交换机名分组：ini 里不同名字可能指向同一台交换机。
func groupBySwitch(queries []NodeQuery, creds map[string]SwitchCred) []SwitchJob {
	var jobs []SwitchJob
	jobIndexByAddress := make(map[string]int)

	for _, query := range queries {
		for _, link := range query.Links {
			if linkProblem(link, creds) != nil {
				continue
			}

			cred := creds[link.Switch]
			index, exists := jobIndexByAddress[cred.Address()]
			if !exists {
				jobs = append(jobs, SwitchJob{Cred: cred})
				index = len(jobs) - 1
				jobIndexByAddress[cred.Address()] = index
			}

			job := &jobs[index]
			if !slices.Contains(job.Names, link.Switch) {
				job.Names = append(job.Names, link.Switch)
			}
			if !slices.Contains(job.Ports, link.Port) {
				job.Ports = append(job.Ports, link.Port)
			}
		}
	}

	return jobs
}

// buildSnapshot 由两条只读命令的输出组装出交换机快照。
func buildSnapshot(bridgeJSON string, ifqueryOutput string, ports []string) SwitchSnapshot {
	entriesByInterface, err := parseBridgeVLANs([]byte(bridgeJSON))
	if err != nil {
		return SwitchSnapshot{Err: fmt.Errorf("%w; output:\n%s", err, previewOutput(bridgeJSON))}
	}

	stanzas := splitIfqueryStanzas(ifqueryOutput)
	snapshot := SwitchSnapshot{
		Ports:       make(map[string]PortObservation, len(ports)),
		BridgeVLANs: expandVLANs(entriesByInterface[bridgeName]),
	}
	for _, port := range ports {
		observation := PortObservation{State: derivePortState(entriesByInterface[port])}
		stanza, isFound := stanzas[port]
		if isFound {
			observation.RawCheck = stanza
			observation.HasCheckFail = hasCheckFailure(stanza)
		} else {
			observation.Err = errors.New("port not in ifquery output")
		}
		snapshot.Ports[port] = observation
	}

	return snapshot
}

// snapshotSwitch 在已登录的连接上查询给定口的状态，只执行两条只读命令。
func snapshotSwitch(client *ssh.Client, conn net.Conn, ports []string) SwitchSnapshot {
	bridgeOutput, err := runRemote(client, conn, bridgeVLANShowCommand())
	if err != nil {
		return SwitchSnapshot{Err: err}
	}

	command, err := ifqueryCheckCommand(ports)
	if err != nil {
		return SwitchSnapshot{Err: err}
	}
	// 有 [fail] 时 ifquery -c 返回非 0，这是正常结果；只有超时、断开或没有输出才算查询失败
	ifqueryOutput, err := runRemote(client, conn, command)
	if err != nil && (isUncertainError(err) || strings.TrimSpace(ifqueryOutput) == "") {
		return SwitchSnapshot{Err: fmt.Errorf("%w: %s", err, previewOutput(ifqueryOutput))}
	}

	return buildSnapshot(bridgeOutput, ifqueryOutput, ports)
}

// querySwitch 登录一台交换机查询，登录失败时整台交换机记同一个错误。
func querySwitch(job SwitchJob, knownHostsPath string) SwitchSnapshot {
	client, conn, err := dialSwitch(job.Cred, knownHostsPath)
	if err != nil {
		return SwitchSnapshot{Err: err}
	}
	defer closeQuietly(client, job.Cred.Address())

	return snapshotSwitch(client, conn, job.Ports)
}

// queryAllSwitches 每台交换机一个 goroutine 并发查询，返回 地址 → 快照。
// 同一台交换机只有一个连接，不挤占 neutron networking-generic-switch 的会话。
func queryAllSwitches(jobs []SwitchJob, knownHostsPath string) map[string]SwitchSnapshot {
	snapshotsByJob := make([]SwitchSnapshot, len(jobs))
	var wg sync.WaitGroup

	for i, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snapshotsByJob[i] = querySwitch(job, knownHostsPath)
		}()
	}
	wg.Wait()

	snapshots := make(map[string]SwitchSnapshot, len(jobs))
	for i, job := range jobs {
		snapshots[job.Cred.Address()] = snapshotsByJob[i]
	}

	return snapshots
}

// runNv 在交换机上执行一条 nv 命令。
func (session switchSession) runNv(timeout time.Duration, args []string) (string, error) {
	return runRemote(session.client, session.conn, remoteNvCommand(timeout, args))
}

// abortWithDetach 在改动出错后丢弃 pending 改动；此前已确认 pending 只有本次改动。
func (session switchSession) abortWithDetach(cause error) ApplyResult {
	output, err := session.runNv(remoteShortTimeout, nvConfigArgs("detach"))
	if err != nil {
		return ApplyResult{Outcome: ApplyUncertain, Err: fmt.Errorf(
			"%s: %w; then nv config detach failed (%v: %s), pending changes may remain, run nv config detach manually",
			session.label, cause, err, previewOutput(output))}
	}

	return ApplyResult{Outcome: ApplyFailed, Err: fmt.Errorf("%s: %w; pending changes discarded by nv config detach", session.label, cause)}
}

// stageChanges 逐个口执行 unset 和 set，改动只进 pending，还没生效。
func (session switchSession) stageChanges(switchPlan SwitchPlan, target Target) error {
	for _, change := range switchPlan.Changes {
		for _, args := range [][]string{nvUnsetArgs(change.Port), nvSetArgs(change.Port, target)} {
			output, err := session.runNv(remoteShortTimeout, args)
			if err != nil {
				return fmt.Errorf("%s failed: %w: %s", humanNvCommand(args), err, previewOutput(output))
			}
		}
	}

	return nil
}

// verifyApplied 验证 apply 后 pending 为空、ifquery -c 全部 pass、内核 VLAN 与目标一致。
func (session switchSession) verifyApplied(switchPlan SwitchPlan, target Target) error {
	diffOutput, err := session.runNv(remoteShortTimeout, nvConfigArgs("diff"))
	if err != nil {
		return fmt.Errorf("nv config diff after apply: %w", err)
	}
	if strings.TrimSpace(diffOutput) != "" {
		return fmt.Errorf("pending changes remain after apply:\n%s", previewOutput(diffOutput))
	}

	snapshot := snapshotSwitch(session.client, session.conn, changedPorts(switchPlan))
	if snapshot.Err != nil {
		return fmt.Errorf("query after apply: %w", snapshot.Err)
	}

	var problems []string
	for _, port := range changedPorts(switchPlan) {
		observation := snapshot.Ports[port]
		switch {
		case observation.Err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", port, observation.Err))
		case !matchesTarget(observation.State, target):
			problems = append(problems, fmt.Sprintf("%s: kernel shows %s", port, describeState(observation.State)))
		case observation.HasCheckFail:
			problems = append(problems, fmt.Sprintf("%s: ifquery -c reports [fail]", port))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}

	return nil
}

// applySwitchPlan 在一台交换机上下发并验证，进度写到 progress。
// 出错就停：不重试、不自动回滚；只有确认 pending 全是本次改动时才 detach。
func applySwitchPlan(switchPlan SwitchPlan, target Target, knownHostsPath string, progress io.Writer) ApplyResult {
	label := switchLabel(strings.Join(switchPlan.Names, ","), switchPlan.Cred)
	client, conn, err := dialSwitch(switchPlan.Cred, knownHostsPath)
	if err != nil {
		return ApplyResult{Outcome: ApplyFailed, Err: fmt.Errorf("%s: %w", label, err)}
	}
	defer closeQuietly(client, switchPlan.Cred.Address())
	session := switchSession{client: client, conn: conn, label: label}

	fmt.Fprintf(progress, "%s: check pending changes\n", label)
	diffOutput, err := session.runNv(remoteShortTimeout, nvConfigArgs("diff"))
	if err != nil {
		return ApplyResult{Outcome: ApplyFailed, Err: fmt.Errorf("%s: nv config diff: %w", label, err)}
	}
	if strings.TrimSpace(diffOutput) != "" {
		return ApplyResult{Outcome: ApplyFailed, Err: fmt.Errorf(
			"%s: pending changes from others exist, not touching this switch:\n%s", label, previewOutput(diffOutput))}
	}

	fmt.Fprintf(progress, "%s: stage %d port(s)\n", label, len(switchPlan.Changes))
	if err := session.stageChanges(switchPlan, target); err != nil {
		return session.abortWithDetach(err)
	}

	fmt.Fprintf(progress, "%s: nv config apply -y\n", label)
	applyOutput, err := session.runNv(remoteApplyTimeout, nvConfigArgs("apply", "-y"))
	if err != nil && isUncertainError(err) {
		// nv 客户端被杀或连接断开时，交换机上的 nvued 可能仍在 apply，detach 可能与它冲突
		return ApplyResult{Outcome: ApplyUncertain, IsApplied: true, Err: fmt.Errorf(
			"%s: apply timed out or connection lost (%v), state unknown; check manually: nv config diff; ifquery -c %s",
			label, err, strings.Join(changedPorts(switchPlan), " "))}
	}
	if err != nil {
		return session.abortWithDetach(fmt.Errorf("nv config apply failed: %w: %s", err, previewOutput(applyOutput)))
	}

	fmt.Fprintf(progress, "%s: verify\n", label)
	if err := session.verifyApplied(switchPlan, target); err != nil {
		return ApplyResult{Outcome: ApplyFailed, IsApplied: true, Err: fmt.Errorf("%s: applied but verification failed: %w", label, err)}
	}

	fmt.Fprintf(progress, "%s: done\n", label)
	return ApplyResult{Outcome: ApplySucceeded}
}
