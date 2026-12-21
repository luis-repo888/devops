package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	testPassword   = "fake%pw@!x=y"
	barrierTimeout = 5 * time.Second
)

// testBed 是两台 leaf、两个节点的标准环境：每个节点两张网卡分别接 leaf-3 和 leaf-4。
type testBed struct {
	env    fakeEnvironment
	leaf3  *fakeSwitch
	leaf4  *fakeSwitch
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func newTestBed(t *testing.T) *testBed {
	t.Helper()
	bed := &testBed{leaf3: startFakeSwitch(t, testPassword), leaf4: startFakeSwitch(t, testPassword)}
	for _, server := range []*fakeSwitch{bed.leaf3, bed.leaf4} {
		server.setAccess("swp47", 3301)
		server.setAccess("swp48", 3301)
	}

	nodes := []fakeNode{
		{UUID: "uuid-1", Name: "gpu-1", Links: []Link{{"leaf-3", "swp47"}, {"leaf-4", "swp47"}}},
		{UUID: "uuid-2", Name: "gpu-2", Links: []Link{{"leaf-3", "swp48"}, {"leaf-4", "swp48"}}},
	}
	bed.env = setupEnvironment(t, nodes, map[string]*fakeSwitch{"leaf-3": bed.leaf3, "leaf-4": bed.leaf4}, testPassword)
	return bed
}

// run 执行一次工具，-config 自动加在最前面。
func (bed *testBed) run(t *testing.T, args ...string) int {
	t.Helper()
	bed.stdout.Reset()
	bed.stderr.Reset()

	exitCode := run(append([]string{"-config", bed.env.ConfigPath}, args...), strings.NewReader(""), &bed.stdout, &bed.stderr)
	if strings.Contains(bed.stdout.String()+bed.stderr.String(), testPassword) {
		t.Error("output must not contain password")
	}
	return exitCode
}

func (bed *testBed) output() string {
	return "stdout:\n" + bed.stdout.String() + "\nstderr:\n" + bed.stderr.String()
}

// assertNoWrites 确认交换机上没有执行过会改配置的命令。
func assertNoWrites(t *testing.T, servers ...*fakeSwitch) {
	t.Helper()
	for _, server := range servers {
		for _, command := range server.executedCommands() {
			if strings.Contains(command, " set ") || strings.Contains(command, " unset ") ||
				strings.Contains(command, "apply") || strings.Contains(command, "detach") {
				t.Errorf("unexpected write command: %s", command)
			}
		}
	}
}

func TestQueryAllOK(t *testing.T) {
	bed := newTestBed(t)

	exitCode := bed.run(t, "gpu-1", "uuid-2")

	if exitCode != exitOK {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	for _, want := range []string{"NODE", "gpu-1", "uuid-2", "access", "3301", "2 nodes, 4 ports: 4 OK"} {
		if !strings.Contains(bed.stdout.String(), want) {
			t.Errorf("missing %q\n%s", want, bed.output())
		}
	}
	if got := bed.env.openstackCallCount(t); got != 2 {
		t.Errorf("openstack calls = %d, want 2", got)
	}
	// 每台交换机只建一个连接，执行两条只读命令
	for _, server := range []*fakeSwitch{bed.leaf3, bed.leaf4} {
		if server.connCount.Load() != 1 || len(server.executedCommands()) != 2 {
			t.Errorf("conns = %d, commands = %v", server.connCount.Load(), server.executedCommands())
		}
	}
	assertNoWrites(t, bed.leaf3, bed.leaf4)
}

func TestQueryDetectsProblems(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.setAccess("swp47", 3302)
	bed.leaf3.markCheckFail("swp48")

	exitCode := bed.run(t, "-v", "gpu-1", "gpu-2", "no-such-node")

	if exitCode != exitProblem {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	for _, want := range []string{"INCONSISTENT", "NOT_APPLIED", "[fail]", "3 nodes, 4 ports: 1 OK, 2 INCONSISTENT, 1 NOT_APPLIED, 1 ERROR"} {
		if !strings.Contains(bed.stdout.String(), want) {
			t.Errorf("missing %q\n%s", want, bed.output())
		}
	}
	if !strings.Contains(bed.stderr.String(), "node no-such-node not found") {
		t.Errorf("stderr:\n%s", bed.stderr.String())
	}
}

func TestQueryNodeFileAndDedup(t *testing.T) {
	bed := newTestBed(t)
	nodeFile := filepath.Join(bed.env.Dir, "nodes.txt")
	writeTestFile(t, nodeFile, "# batch\ngpu-1\ngpu-2\n")

	exitCode := bed.run(t, "-f", nodeFile, "gpu-1")

	if exitCode != exitOK || !strings.Contains(bed.stdout.String(), "2 nodes, 4 ports") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
}

func TestQueryOpenstackAuthFailure(t *testing.T) {
	bed := newTestBed(t)
	writeTestFile(t, filepath.Join(bed.env.Dir, "auth_fail"), "")

	exitCode := bed.run(t, "gpu-1")

	if exitCode != exitProblem || !strings.Contains(bed.stderr.String(), "HTTP 401") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
	if bed.leaf3.connCount.Load() != 0 {
		t.Error("must not connect switches when openstack fails")
	}
}

func TestQuerySwitchesConcurrently(t *testing.T) {
	bed := newTestBed(t)

	// 两台交换机都开始执行命令后才放行：如果是串行查询，第一台会一直等到超时
	var arrivedCount atomic.Int32
	allArrived := make(chan struct{})
	var isBarrierTimeout atomic.Bool
	waitForOther := func() {
		if arrivedCount.Add(1) == 2 {
			close(allArrived)
		}
		select {
		case <-allArrived:
		case <-time.After(barrierTimeout):
			isBarrierTimeout.Store(true)
		}
	}
	var onceA, onceB atomic.Bool
	bed.leaf3.beforeExec = func(string) {
		if onceA.CompareAndSwap(false, true) {
			waitForOther()
		}
	}
	bed.leaf4.beforeExec = func(string) {
		if onceB.CompareAndSwap(false, true) {
			waitForOther()
		}
	}

	exitCode := bed.run(t, "gpu-1")

	if exitCode != exitOK || isBarrierTimeout.Load() {
		t.Errorf("exit = %d, barrier timeout = %v\n%s", exitCode, isBarrierTimeout.Load(), bed.output())
	}
}

func TestQueryWrongPasswordNoRetry(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.password = "rotated"

	exitCode := bed.run(t, "gpu-1", "gpu-2")

	if exitCode != exitProblem {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	// 同一台交换机的错误只报一次
	if got := strings.Count(bed.stderr.String(), "authentication failed"); got != 1 {
		t.Errorf("auth error count = %d\n%s", got, bed.output())
	}
	if bed.leaf4.connCount.Load() != 1 {
		t.Errorf("wrong password must not retry, conns = %d", bed.leaf4.connCount.Load())
	}
}

func TestQueryHostKeyProblems(t *testing.T) {
	bed := newTestBed(t)
	// leaf-3 登记的是另一台机器的 key（不匹配），leaf-4 没有登记（未知）
	other := startFakeSwitch(t, testPassword)
	writeKnownHosts(t, bed.env.KnownHostsPath, map[string]ssh.PublicKey{bed.leaf3.Address(): other.ecdsaKey})

	exitCode := bed.run(t, "gpu-1")

	if exitCode != exitProblem {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	if !strings.Contains(bed.stderr.String(), "does not match known_hosts") {
		t.Errorf("missing mismatch warning\n%s", bed.output())
	}
	if !strings.Contains(bed.stderr.String(), "not in") || !strings.Contains(bed.stderr.String(), "ssh-keyscan -t ecdsa") {
		t.Errorf("missing unknown host hint\n%s", bed.output())
	}
	if bed.leaf4.connCount.Load() != 0 {
		t.Error("unknown host must not be connected")
	}
}

func TestQuerySwitchUnreachable(t *testing.T) {
	bed := newTestBed(t)
	if err := bed.leaf4.listener.Close(); err != nil {
		t.Fatal(err)
	}

	exitCode := bed.run(t, "gpu-1")

	if exitCode != exitProblem || !strings.Contains(bed.stderr.String(), "connect") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
	// 另一台交换机不受影响
	if !strings.Contains(bed.stdout.String(), "1 nodes, 2 ports: 1 OK, 1 ERROR") {
		t.Errorf("leaf-3 must still be OK\n%s", bed.output())
	}
}

func TestPrintOnlyChangedPorts(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.setAccess("swp47", 3302)

	exitCode := bed.run(t, "-mode", "access", "-vlan", "3301", "--print", "gpu-1", "gpu-2")

	if exitCode != exitOK {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	for _, want := range []string{
		"2 个节点、4 个口统一下发 access 3301",
		"需要修改 1 个口，其余 3 个口已是 access 3301",
		"swp47: access 3302 -> access 3301",
		"ssh -p " + bed.leaf4.Port() + " ironic@127.0.0.1",
		"nv set interface swp47 bridge domain br_default access 3301",
	} {
		if !strings.Contains(bed.stdout.String(), want) {
			t.Errorf("missing %q\n%s", want, bed.output())
		}
	}
	if strings.Contains(bed.stdout.String(), "swp48 bridge domain") {
		t.Errorf("unchanged port must not be printed\n%s", bed.output())
	}
	assertNoWrites(t, bed.leaf3, bed.leaf4)
}

func TestPrintNothingToChange(t *testing.T) {
	bed := newTestBed(t)

	exitCode := bed.run(t, "-mode", "access", "-vlan", "3301", "--print", "gpu-1")

	if exitCode != exitOK || !strings.Contains(bed.stdout.String(), "无需修改") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
}

func TestPrintRejectsVLANNotInBridge(t *testing.T) {
	bed := newTestBed(t)

	exitCode := bed.run(t, "-mode", "access", "-vlan", "3999", "--print", "gpu-1")

	if exitCode != exitProblem || !strings.Contains(bed.stderr.String(), "VLAN 3999 not in br_default") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
}

func TestPrintSkipsErrorPorts(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.password = "rotated"

	exitCode := bed.run(t, "-mode", "access", "-vlan", "3302", "--print", "gpu-1")

	if exitCode != exitProblem {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	if !strings.Contains(bed.stdout.String(), "已跳过") || strings.Contains(bed.stdout.String(), "ssh -p "+bed.leaf4.Port()) {
		t.Errorf("error switch must be skipped\n%s", bed.output())
	}
}

func TestApplyAccessSuccess(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.setAccess("swp47", 3302)

	exitCode := bed.run(t, "-mode", "access", "-vlan", "3301", "--apply", "-yes", "gpu-1")

	if exitCode != exitOK {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	if !strings.Contains(bed.stdout.String(), "已修改并验证通过") || !strings.Contains(bed.stdout.String(), "1 nodes, 2 ports: 2 OK") {
		t.Errorf("summary\n%s", bed.output())
	}
	assertNoWrites(t, bed.leaf3)
	if !bed.leaf4.hasCommand("nv set interface swp47 bridge domain br_default access 3301") {
		t.Errorf("leaf-4 commands = %v", bed.leaf4.executedCommands())
	}
	for _, command := range bed.leaf4.executedCommands() {
		if !strings.HasPrefix(command, timeoutPath+" ") {
			t.Errorf("command without timeout: %s", command)
		}
	}
}

func TestApplyTrunkSuccess(t *testing.T) {
	bed := newTestBed(t)

	exitCode := bed.run(t, "-mode", "trunk", "-vlan", "3301-3303,3310", "--apply", "-yes", "gpu-2")

	if exitCode != exitOK {
		t.Fatalf("exit = %d\n%s", exitCode, bed.output())
	}
	if !strings.Contains(bed.stdout.String(), "3301-3303,3310 native=1") {
		t.Errorf("table\n%s", bed.output())
	}
	if strings.Count(bed.stdout.String(), "已修改并验证通过") != 2 {
		t.Errorf("both switches must be changed\n%s", bed.output())
	}
}

func TestApplyNeedsConfirmation(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.setAccess("swp47", 3302)

	exitCode := run([]string{"-config", bed.env.ConfigPath, "-mode", "access", "-vlan", "3301", "--apply", "gpu-1"},
		strings.NewReader("no\n"), &bed.stdout, &bed.stderr)
	if exitCode != exitProblem || !strings.Contains(bed.stdout.String(), "已取消") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
	assertNoWrites(t, bed.leaf4)

	bed.stdout.Reset()
	exitCode = run([]string{"-config", bed.env.ConfigPath, "-mode", "access", "-vlan", "3301", "--apply", "gpu-1"},
		strings.NewReader("yes\n"), &bed.stdout, &bed.stderr)
	if exitCode != exitOK {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
}

func TestApplyRefusesNonTerminalStdin(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.setAccess("swp47", 3302)
	// 模拟 echo yes | baremetal-vlan ...：管道里的 yes 不能当成人工确认
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if _, err := writer.WriteString("yes\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	exitCode := run([]string{"-config", bed.env.ConfigPath, "-mode", "access", "-vlan", "3301", "--apply", "gpu-1"},
		reader, &bed.stdout, &bed.stderr)

	if exitCode != exitProblem || !strings.Contains(bed.stdout.String(), "stdin 不是终端") {
		t.Errorf("exit = %d\n%s", exitCode, bed.output())
	}
	assertNoWrites(t, bed.leaf4)
}

// applyWithFault 让 gpu-1 的两个口都需要修改，给先处理的 leaf-3 注入故障后执行下发。
func applyWithFault(t *testing.T, faults switchFaults) (*testBed, int) {
	t.Helper()
	bed := newTestBed(t)
	bed.leaf3.setAccess("swp47", 3302)
	bed.leaf4.setAccess("swp47", 3302)
	bed.leaf3.setFaults(faults)

	exitCode := bed.run(t, "-mode", "access", "-vlan", "3301", "--apply", "-yes", "gpu-1")
	return bed, exitCode
}

func TestApplyFaults(t *testing.T) {
	tests := []struct {
		name         string
		faults       switchFaults
		wantExit     int
		wantStderr   string
		wantDetach   bool
		wantRollback bool
	}{
		{name: "pending from others", faults: switchFaults{PendingFromOthers: true}, wantExit: exitProblem,
			wantStderr: "pending changes from others exist"},
		{name: "set fails", faults: switchFaults{SetFails: true}, wantExit: exitProblem,
			wantStderr: "discarded by nv config detach", wantDetach: true},
		{name: "apply fails", faults: switchFaults{ApplyFails: true}, wantExit: exitProblem,
			wantStderr: "nv config apply failed", wantDetach: true},
		{name: "apply times out", faults: switchFaults{ApplyTimesOut: true}, wantExit: exitUncertain,
			wantStderr: "state unknown", wantRollback: true},
		{name: "connection lost on apply", faults: switchFaults{ApplyDropsConn: true}, wantExit: exitUncertain,
			wantStderr: "state unknown", wantRollback: true},
		{name: "verify mismatch", faults: switchFaults{ApplyWrongVLAN: true}, wantExit: exitProblem,
			wantStderr: "verification failed: swp47: kernel shows access 3302", wantRollback: true},
		{name: "detach fails", faults: switchFaults{SetFails: true, DetachFails: true}, wantExit: exitUncertain,
			wantStderr: "pending changes may remain", wantDetach: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bed, exitCode := applyWithFault(t, test.faults)

			if exitCode != test.wantExit {
				t.Errorf("exit = %d, want %d", exitCode, test.wantExit)
			}
			if !strings.Contains(bed.stderr.String(), test.wantStderr) {
				t.Errorf("stderr missing %q", test.wantStderr)
			}
			if bed.leaf3.hasCommand("config detach") != test.wantDetach {
				t.Errorf("detach executed = %v, want %v", !test.wantDetach, test.wantDetach)
			}
			if strings.Contains(bed.stdout.String(), "回滚命令") != test.wantRollback {
				t.Errorf("rollback printed = %v, want %v", !test.wantRollback, test.wantRollback)
			}
			// 出错就停：后面的交换机不动
			assertNoWrites(t, bed.leaf4)
			if !strings.Contains(bed.stdout.String(), "未处理") {
				t.Error("leaf-4 must be reported as untouched")
			}
			if t.Failed() {
				t.Log(bed.output())
			}
		})
	}
}

func TestApplyTrunkToAccess(t *testing.T) {
	bed := newTestBed(t)
	bed.leaf4.setTrunk("swp47", []int{3301, 3302, 3303})

	exitCode := bed.run(t, "gpu-1")
	if exitCode != exitProblem || !strings.Contains(bed.stdout.String(), "trunk   3301-3303 native=1  INCONSISTENT") {
		t.Errorf("query exit = %d\n%s", exitCode, bed.output())
	}

	exitCode = bed.run(t, "-mode", "access", "-vlan", "3301", "--apply", "-yes", "gpu-1")
	if exitCode != exitOK {
		t.Fatalf("apply exit = %d\n%s", exitCode, bed.output())
	}
	if !strings.Contains(bed.stdout.String(), "swp47: trunk 3301-3303 native=1 -> access 3301") {
		t.Errorf("plan\n%s", bed.output())
	}
	// 先 unset 再 set，避免 trunk 的 VLAN 列表残留
	commands := bed.leaf4.executedCommands()
	unsetIndex := slices.IndexFunc(commands, func(command string) bool { return strings.Contains(command, "nv unset interface swp47") })
	setIndex := slices.IndexFunc(commands, func(command string) bool { return strings.Contains(command, "nv set interface swp47") })
	if unsetIndex < 0 || setIndex < unsetIndex {
		t.Errorf("commands = %v", commands)
	}
}
