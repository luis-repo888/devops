package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	fakeNativeVLAN    = 1
	exitStatusFailure = 1
)

// 假交换机 br_default 上的 VLAN，与现网 bridge-vids 形式相同
var fakeBridgeVLANs = []int{13, 100, 101, 3300, 3301, 3302, 3303, 3304, 3305, 3310, 4092}

// switchFaults 是假交换机的故障注入开关。
type switchFaults struct {
	PendingFromOthers bool // 一开始就有别人没 apply 的改动
	SetFails          bool // nv set 报错
	ApplyFails        bool // nv config apply 明确失败
	ApplyTimesOut     bool // nv config apply 被远端 timeout 杀掉，返回 124
	ApplyDropsConn    bool // nv config apply 时连接断开
	ApplyWrongVLAN    bool // apply 成功但内核生效的 VLAN 不对
	DetachFails       bool // nv config detach 报错
}

// fakeSwitch 是测试用的 Cumulus 交换机：本地 SSH 服务端，按白名单命令维护端口状态。
type fakeSwitch struct {
	t        *testing.T
	listener net.Listener
	password string
	ecdsaKey ssh.PublicKey
	config   *ssh.ServerConfig

	mu         sync.Mutex
	running    map[string][]bridgeVLANEntry
	pending    map[string][]string
	failPorts  map[string]bool
	faults     switchFaults
	commands   []string
	connCount  atomic.Int32
	beforeExec func(command string)
}

// newSigner 生成一个随机 host key。
func newSigner(t *testing.T, keyType string) ssh.Signer {
	t.Helper()

	var privateKey any
	var err error
	if keyType == "ecdsa" {
		privateKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	} else {
		_, privateKey, err = ed25519.GenerateKey(rand.Reader)
	}
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// startFakeSwitch 启动一台假交换机；同时提供 ed25519 和 ecdsa host key，known_hosts 只登记 ecdsa，与现网一致。
func startFakeSwitch(t *testing.T, password string) *fakeSwitch {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	server := &fakeSwitch{
		t:         t,
		listener:  listener,
		password:  password,
		running:   make(map[string][]bridgeVLANEntry),
		pending:   make(map[string][]string),
		failPorts: make(map[string]bool),
	}
	server.config = &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, attempt []byte) (*ssh.Permissions, error) {
			if string(attempt) == server.password {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
	}
	server.config.AddHostKey(newSigner(t, "ed25519"))
	ecdsaSigner := newSigner(t, "ecdsa")
	server.config.AddHostKey(ecdsaSigner)
	server.ecdsaKey = ecdsaSigner.PublicKey()

	go server.serve()
	t.Cleanup(func() {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close listener: %v", err)
		}
	})

	return server
}

// Port 返回监听端口。
func (server *fakeSwitch) Port() string {
	return strconv.Itoa(server.listener.Addr().(*net.TCPAddr).Port)
}

// Address 返回监听地址。
func (server *fakeSwitch) Address() string {
	return server.listener.Addr().String()
}

// setAccess 把口设成 access 某个 VLAN（运行态和配置都一致）。
func (server *fakeSwitch) setAccess(port string, vlan int) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.running[port] = accessEntries(vlan)
}

// setTrunk 把口设成 trunk。
func (server *fakeSwitch) setTrunk(port string, vlans []int) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.running[port] = trunkEntries(vlans)
}

// markCheckFail 让 ifquery -c 对该口报 [fail]，模拟配置文件与运行态不一致。
func (server *fakeSwitch) markCheckFail(port string) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.failPorts[port] = true
}

// setFaults 设置故障注入。
func (server *fakeSwitch) setFaults(faults switchFaults) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.faults = faults
	if faults.PendingFromOthers {
		server.pending["swp1"] = []string{"set", "description", "someone"}
	}
}

// executedCommands 返回执行过的全部命令。
func (server *fakeSwitch) executedCommands() []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	return slices.Clone(server.commands)
}

// hasCommand 判断是否执行过包含某段文本的命令。
func (server *fakeSwitch) hasCommand(fragment string) bool {
	for _, command := range server.executedCommands() {
		if strings.Contains(command, fragment) {
			return true
		}
	}
	return false
}

func accessEntries(vlan int) []bridgeVLANEntry {
	return []bridgeVLANEntry{{VLAN: vlan, Flags: []string{flagPVID, flagUntagged}}}
}

func trunkEntries(vlans []int) []bridgeVLANEntry {
	entries := []bridgeVLANEntry{{VLAN: fakeNativeVLAN, Flags: []string{flagPVID, flagUntagged}}}
	for _, vlan := range vlans {
		entries = append(entries, bridgeVLANEntry{VLAN: vlan, Flags: []string{}})
	}
	return entries
}

func (server *fakeSwitch) serve() {
	for {
		conn, err := server.listener.Accept()
		if err != nil {
			return
		}
		server.connCount.Add(1)
		go server.handleConn(conn)
	}
}

func (server *fakeSwitch) handleConn(conn net.Conn) {
	serverConn, channels, requests, err := ssh.NewServerConn(conn, server.config)
	if err != nil {
		return
	}
	defer func() { _ = serverConn.Close() }()
	go ssh.DiscardRequests(requests)

	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go server.handleSession(serverConn, channel, channelRequests)
	}
}

func (server *fakeSwitch) handleSession(serverConn *ssh.ServerConn, channel ssh.Channel, requests <-chan *ssh.Request) {
	defer func() { _ = channel.Close() }()

	for request := range requests {
		if request.Type != "exec" {
			_ = request.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(request.Payload, &payload); err != nil {
			_ = request.Reply(false, nil)
			return
		}
		_ = request.Reply(true, nil)

		if server.beforeExec != nil {
			server.beforeExec(payload.Command)
		}
		output, status, isDropped := server.execute(payload.Command)
		if isDropped {
			_ = serverConn.Close()
			return
		}
		_, _ = channel.Write([]byte(output))
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		return
	}
}

// execute 执行一条命令，返回输出、退出码和是否断开连接。
func (server *fakeSwitch) execute(command string) (string, uint32, bool) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.commands = append(server.commands, command)

	fields := strings.Fields(command)
	if len(fields) < 3 || fields[0] != timeoutPath {
		return "command must be wrapped in timeout\n", exitStatusFailure, false
	}
	args := fields[2:]

	switch args[0] {
	case bridgePath:
		return server.bridgeVLANJSON(), 0, false
	case ifqueryPath:
		return server.ifqueryCheck(args[2:])
	case nvPath:
		return server.runNv(args[1:])
	default:
		return "command not allowed\n", exitStatusFailure, false
	}
}

func (server *fakeSwitch) bridgeVLANJSON() string {
	interfaces := []bridgeVLANInterface{{Ifname: bridgeName, VLANs: trunkEntries(fakeBridgeVLANs)}}
	ports := make([]string, 0, len(server.running))
	for port := range server.running {
		ports = append(ports, port)
	}
	slices.Sort(ports)
	for _, port := range ports {
		interfaces = append(interfaces, bridgeVLANInterface{Ifname: port, VLANs: server.running[port]})
	}

	raw, err := json.Marshal(interfaces)
	if err != nil {
		server.t.Errorf("marshal bridge vlan: %v", err)
	}
	return string(raw)
}

func (server *fakeSwitch) ifqueryCheck(ports []string) (string, uint32, bool) {
	var output strings.Builder
	status := uint32(0)

	for _, port := range ports {
		result := "[pass]"
		if server.failPorts[port] {
			result = "[fail]"
			status = exitStatusFailure
		}
		state := derivePortState(server.running[port])
		line := "bridge-vids " + formatVLANList(state.VLANs)
		if state.Mode == ModeAccess {
			line = "bridge-access " + formatVLANList(state.VLANs)
		}
		fmt.Fprintf(&output, "auto %s\niface %s\n    %-40s %s\n\n", port, port, line, result)
	}

	return output.String(), status, false
}

func (server *fakeSwitch) runNv(args []string) (string, uint32, bool) {
	command := strings.Join(args, " ")

	switch {
	case command == "config diff":
		var lines []string
		for port, change := range server.pending {
			lines = append(lines, fmt.Sprintf("- %s: %s", port, strings.Join(change, " ")))
		}
		slices.Sort(lines)
		return strings.Join(lines, "\n"), 0, false
	case command == "config detach":
		if server.faults.DetachFails {
			return "Error: detach failed\n", exitStatusFailure, false
		}
		clear(server.pending)
		return "", 0, false
	case command == "config apply -y":
		return server.applyPending()
	case len(args) >= 6 && args[0] == "unset" && args[1] == "interface":
		server.pending[args[2]] = []string{"unset"}
		return "", 0, false
	case len(args) == 8 && args[0] == "set" && args[1] == "interface":
		if server.faults.SetFails {
			return "Error: Invalid config\n", exitStatusFailure, false
		}
		server.pending[args[2]] = []string{args[6], args[7]}
		return "", 0, false
	default:
		return "unknown nv command\n", exitStatusFailure, false
	}
}

func (server *fakeSwitch) applyPending() (string, uint32, bool) {
	switch {
	case server.faults.ApplyDropsConn:
		return "", 0, true
	case server.faults.ApplyTimesOut:
		return "", timeoutExitStatus, false
	case server.faults.ApplyFails:
		return "Error: apply failed: reload failed\n", exitStatusFailure, false
	}

	for port, change := range server.pending {
		if len(change) < 2 {
			server.running[port] = trunkEntries(fakeBridgeVLANs)
			continue
		}
		vlans, err := parseVLANList(change[1])
		if err != nil {
			return "Error: bad vlan\n", exitStatusFailure, false
		}
		if server.faults.ApplyWrongVLAN {
			vlans = []int{vlans[0] + 1}
		}
		if change[0] == "access" {
			server.running[port] = accessEntries(vlans[0])
		} else {
			server.running[port] = trunkEntries(vlans)
		}
	}
	clear(server.pending)

	return "applied\n", 0, false
}

// writeKnownHosts 写一个 known_hosts，地址 → 公钥。
func writeKnownHosts(t *testing.T, path string, keysByAddress map[string]ssh.PublicKey) {
	t.Helper()

	var lines []string
	for address, key := range keysByAddress {
		lines = append(lines, knownhosts.Line([]string{knownhosts.Normalize(address)}, key))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeEnvironment 是一次端到端测试的环境：假 openstack、ini、HOME 下的 known_hosts。
type fakeEnvironment struct {
	ConfigPath     string
	KnownHostsPath string
	CallLogPath    string
	Dir            string
}

// fakeNode 是假 Ironic 里的一个节点。
type fakeNode struct {
	UUID  string
	Name  string
	Links []Link
}

// fakeOpenstackScript 模拟 openstack CLI：按第 2 个参数返回节点或端口列表，每次调用记一行日志。
const fakeOpenstackScript = `#!/bin/sh
echo "$*" >> "%[1]s/calls.log"
if [ -f "%[1]s/auth_fail" ]; then
    echo "The request you have made requires authentication. (HTTP 401)" >&2
    exit 1
fi
cat "%[1]s/$2.json"
`

// setupEnvironment 准备假 openstack、HOME 下的 known_hosts 和交换机 ini。
func setupEnvironment(t *testing.T, nodes []fakeNode, switches map[string]*fakeSwitch, password string) fakeEnvironment {
	t.Helper()
	dir := t.TempDir()

	script := fmt.Sprintf(fakeOpenstackScript, dir)
	if err := os.WriteFile(filepath.Join(dir, "openstack"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var nodeRows, portRows []string
	for _, node := range nodes {
		nodeRows = append(nodeRows, fmt.Sprintf(`{"UUID": %q, "Name": %q}`, node.UUID, node.Name))
		for _, link := range node.Links {
			portRows = append(portRows, fmt.Sprintf(
				`{"Node UUID": %q, "Local Link Connection": {"switch_info": %q, "port_id": %q, "switch_id": "aa:bb"}}`,
				node.UUID, link.Switch, link.Port))
		}
	}
	writeTestFile(t, filepath.Join(dir, "node.json"), "["+strings.Join(nodeRows, ",")+"]")
	writeTestFile(t, filepath.Join(dir, "port.json"), "["+strings.Join(portRows, ",")+"]")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	keysByAddress := make(map[string]ssh.PublicKey)
	var ini strings.Builder
	ini.WriteString("[DEFAULT]\npassword = not-a-switch\n\n")
	names := make([]string, 0, len(switches))
	for name := range switches {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		server := switches[name]
		keysByAddress[server.Address()] = server.ecdsaKey
		fmt.Fprintf(&ini, "[genericswitch:%s]\ndevice_type = netmiko_cumulus_nvue\nip = 127.0.0.1\nport = %s\nusername = ironic\npassword = %s\n\n",
			name, server.Port(), password)
	}

	homeDir := filepath.Join(dir, "home")
	if err := os.MkdirAll(filepath.Join(homeDir, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	knownHostsPath := filepath.Join(homeDir, ".ssh", "known_hosts")
	writeKnownHosts(t, knownHostsPath, keysByAddress)
	t.Setenv("HOME", homeDir)

	configPath := filepath.Join(dir, "switch.ini")
	writeTestFile(t, configPath, ini.String())

	return fakeEnvironment{ConfigPath: configPath, KnownHostsPath: knownHostsPath, CallLogPath: filepath.Join(dir, "calls.log"), Dir: dir}
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// openstackCallCount 返回假 openstack 被调用的次数。
func (env fakeEnvironment) openstackCallCount(t *testing.T) int {
	t.Helper()
	content, err := os.ReadFile(env.CallLogPath)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(content), "\n")
}
