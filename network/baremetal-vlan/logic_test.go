package main

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestParseVLANList(t *testing.T) {
	tests := []struct {
		spec    string
		want    []int
		wantErr bool
	}{
		{spec: "3301", want: []int{3301}},
		{spec: "3303-3305,3301,3304", want: []int{3301, 3303, 3304, 3305}},
		{spec: " 100 , 101 ", want: []int{100, 101}},
		{spec: "", wantErr: true},
		{spec: "0", wantErr: true},
		{spec: "4095", wantErr: true},
		{spec: "3305-3301", wantErr: true},
		{spec: "33a", wantErr: true},
		{spec: "1;reboot", wantErr: true},
	}

	for _, test := range tests {
		got, err := parseVLANList(test.spec)
		if test.wantErr {
			if err == nil {
				t.Errorf("parseVLANList(%q) want error, got %v", test.spec, got)
			}
			continue
		}
		if err != nil || !slices.Equal(got, test.want) {
			t.Errorf("parseVLANList(%q) = %v, %v; want %v", test.spec, got, err, test.want)
		}
	}
}

func TestFormatVLANList(t *testing.T) {
	got := formatVLANList([]int{1, 3301, 3302, 3303, 3305, 3310, 3311})
	if got != "1,3301-3303,3305,3310-3311" {
		t.Errorf("formatVLANList = %q", got)
	}
}

func TestParseTarget(t *testing.T) {
	if _, err := parseTarget("access", "3301,3302"); err == nil {
		t.Error("access with two VLANs must fail")
	}
	if _, err := parseTarget("hybrid", "3301"); err == nil {
		t.Error("unknown mode must fail")
	}

	target, err := parseTarget("trunk", "3301-3303")
	if err != nil {
		t.Fatal(err)
	}
	if target.String() != "trunk 3301-3303" {
		t.Errorf("target = %s", target)
	}
}

func TestDerivePortState(t *testing.T) {
	tests := []struct {
		name    string
		entries []bridgeVLANEntry
		want    PortState
	}{
		{name: "none", want: PortState{Mode: ModeNone}},
		{name: "access", entries: accessEntries(3301), want: PortState{Mode: ModeAccess, VLANs: []int{3301}}},
		{
			name:    "trunk with native",
			entries: trunkEntries([]int{3301, 3302}),
			want:    PortState{Mode: ModeTrunk, VLANs: []int{3301, 3302}, Native: 1},
		},
		{
			name: "trunk range entry",
			entries: []bridgeVLANEntry{
				{VLAN: 1, Flags: []string{flagPVID, flagUntagged}},
				{VLAN: 3301, VLANEnd: 3303},
			},
			want: PortState{Mode: ModeTrunk, VLANs: []int{3301, 3302, 3303}, Native: 1},
		},
		{
			name:    "single tagged VLAN without PVID is trunk",
			entries: []bridgeVLANEntry{{VLAN: 3301}},
			want:    PortState{Mode: ModeTrunk, VLANs: []int{3301}},
		},
	}

	for _, test := range tests {
		got := derivePortState(test.entries)
		if !got.Equal(test.want) {
			t.Errorf("%s: got %+v, want %+v", test.name, got, test.want)
		}
	}
}

func TestParseBridgeVLANs(t *testing.T) {
	raw := `[{"ifname":"br_default","vlans":[{"vlan":1,"flags":["PVID","Egress Untagged"]},{"vlan":3300,"vlanEnd":3302}]},
{"ifname":"swp48","vlans":[{"vlan":3301,"flags":["PVID","Egress Untagged"]}]}]`

	entries, err := parseBridgeVLANs([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := expandVLANs(entries[bridgeName]); !slices.Equal(got, []int{1, 3300, 3301, 3302}) {
		t.Errorf("bridge VLANs = %v", got)
	}
	if got := derivePortState(entries["swp48"]); got.Describe() != "3301" || got.Mode != ModeAccess {
		t.Errorf("swp48 = %+v", got)
	}

	if _, err := parseBridgeVLANs([]byte("Error: not json")); err == nil {
		t.Error("invalid JSON must fail")
	}
}

func TestSplitIfqueryStanzas(t *testing.T) {
	output := `auto swp47
iface swp47
    bridge-access 3301                     [pass]

auto swp48
iface swp48
    bridge-access 3302                     [fail]
`
	stanzas := splitIfqueryStanzas(output)
	if hasCheckFailure(stanzas["swp47"]) || !hasCheckFailure(stanzas["swp48"]) {
		t.Errorf("stanzas = %#v", stanzas)
	}
}

func TestMergeNodes(t *testing.T) {
	fromFile := parseNodeFile("# batch 1\nnode-a\n\n  node-b  \nnode-a\n")
	got := mergeNodes(fromFile, []string{"node-c", "node-b"})
	if !slices.Equal(got, []string{"node-a", "node-b", "node-c"}) {
		t.Errorf("mergeNodes = %v", got)
	}
}

func TestValidatePort(t *testing.T) {
	for _, port := range []string{"swp1", "swp48", "swp1s3"} {
		if err := validatePort(port); err != nil {
			t.Errorf("%s: %v", port, err)
		}
	}
	for _, port := range []string{"", "eth0", "swp1;reboot", "swp1 swp2", "swp$(id)"} {
		if err := validatePort(port); err == nil {
			t.Errorf("%q must be rejected", port)
		}
	}
}

func TestNvCommandsShareArgs(t *testing.T) {
	target := Target{Mode: ModeTrunk, VLANs: []int{3301, 3302, 3303, 3310}}
	args := nvSetArgs("swp48", target)

	human := humanNvCommand(args)
	if human != "nv set interface swp48 bridge domain br_default vlan 3301-3303,3310" {
		t.Errorf("human = %q", human)
	}
	remote := remoteNvCommand(remoteShortTimeout, args)
	if remote.Line != "/usr/bin/timeout 30 /usr/bin/nv set interface swp48 bridge domain br_default vlan 3301-3303,3310" {
		t.Errorf("remote = %q", remote.Line)
	}

	access := humanNvCommand(nvSetArgs("swp48", Target{Mode: ModeAccess, VLANs: []int{3301}}))
	if access != "nv set interface swp48 bridge domain br_default access 3301" {
		t.Errorf("access = %q", access)
	}
}

func TestResolveNodes(t *testing.T) {
	nodes := []NodeRecord{{UUID: "uuid-1", Name: "gpu-1"}, {UUID: "uuid-2", Name: "gpu-2"}}
	ports := []PortRecord{
		{NodeUUID: "uuid-1", Switch: "leaf-4", Port: "swp48"},
		{NodeUUID: "uuid-1", Switch: "leaf-3", Port: "swp48"},
		{NodeUUID: "uuid-1"},
		{NodeUUID: "uuid-2"},
	}

	queries := resolveNodes([]string{"gpu-1", "uuid-2", "missing"}, nodes, ports)

	if queries[0].UUID != "uuid-1" || queries[0].MissingCount != 1 || queries[0].Links[0].Switch != "leaf-3" {
		t.Errorf("gpu-1 = %+v", queries[0])
	}
	if queries[1].Err == nil {
		t.Error("node without LLDP must be an error")
	}
	if queries[2].Err == nil || !strings.Contains(queries[2].Err.Error(), "not found") {
		t.Errorf("missing = %+v", queries[2])
	}
}

func TestParsePortList(t *testing.T) {
	raw := `[{"Node UUID": "uuid-1", "Local Link Connection": {"switch_info": "leaf-3", "port_id": "swp48"}},
{"Node UUID": "uuid-2", "Local Link Connection": {}}]`

	ports, err := parsePortList([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if ports[0].Switch != "leaf-3" || ports[0].Port != "swp48" || ports[1].Switch != "" {
		t.Errorf("ports = %+v", ports)
	}
}

// buildTestRows 组装一个节点两口的结果行：两口分别处于给定状态。
func buildTestRows(stateA PortState, stateB PortState, target *Target) ([]PortRow, map[string]SwitchSnapshot) {
	creds := map[string]SwitchCred{
		"leaf-3": {IP: "192.0.2.3", Port: "22", Username: "ironic", Password: "x"},
		"leaf-4": {IP: "192.0.2.4", Port: "22", Username: "ironic", Password: "x"},
	}
	bridgeVLANs := []int{3301, 3302, 3303}
	snapshots := map[string]SwitchSnapshot{
		"192.0.2.3:22": {Ports: map[string]PortObservation{"swp48": {State: stateA}}, BridgeVLANs: bridgeVLANs},
		"192.0.2.4:22": {Ports: map[string]PortObservation{"swp48": {State: stateB}}, BridgeVLANs: bridgeVLANs},
	}
	queries := []NodeQuery{{Input: "gpu-1", Links: []Link{{"leaf-3", "swp48"}, {"leaf-4", "swp48"}}}}

	return buildRows(queries, creds, snapshots, target), snapshots
}

func TestBuildRowsInconsistent(t *testing.T) {
	access3301 := PortState{Mode: ModeAccess, VLANs: []int{3301}}
	access3302 := PortState{Mode: ModeAccess, VLANs: []int{3302}}

	rows, _ := buildTestRows(access3301, access3301, nil)
	if rows[0].Status != StatusOK || rows[1].Status != StatusOK {
		t.Errorf("same VLAN: %v %v", rows[0].Status, rows[1].Status)
	}

	rows, _ = buildTestRows(access3301, access3302, nil)
	if rows[0].Status != StatusInconsistent || rows[1].Status != StatusInconsistent {
		t.Errorf("different VLAN: %v %v", rows[0].Status, rows[1].Status)
	}
}

func TestBuildRowsAllPortsError(t *testing.T) {
	queries := []NodeQuery{{Input: "gpu-1", Links: []Link{{"leaf-x", "swp48"}}}}
	rows := buildRows(queries, map[string]SwitchCred{}, map[string]SwitchSnapshot{}, nil)

	if rows[0].Status != StatusError || !strings.Contains(rows[0].Problem.Error(), "not found in switch config") {
		t.Errorf("row = %+v", rows[0])
	}
}

func TestBuildPlan(t *testing.T) {
	target := Target{Mode: ModeAccess, VLANs: []int{3301}}
	rows, snapshots := buildTestRows(
		PortState{Mode: ModeAccess, VLANs: []int{3301}},
		PortState{Mode: ModeAccess, VLANs: []int{3302}},
		&target)

	plan, err := buildPlan(rows, snapshots, target, 1)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ChangeCount() != 1 || plan.Unchanged != 1 || plan.Switches[0].Names[0] != "leaf-4" {
		t.Fatalf("plan = %+v", plan)
	}

	notice := formatNotice(plan)
	for _, want := range []string{"1 个节点、2 个口统一下发 access 3301", "需要修改 1 个口", "其余 1 个口", "分批执行"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice missing %q:\n%s", want, notice)
		}
	}

	commands := formatCommands(plan)
	wantCommands := []string{
		"ssh ironic@192.0.2.4",
		"nv config diff",
		"nv unset interface swp48 bridge domain br_default",
		"nv set interface swp48 bridge domain br_default access 3301",
		"nv config apply -y",
		"ifquery -c swp48",
	}
	for _, want := range wantCommands {
		if !strings.Contains(commands, want) {
			t.Errorf("commands missing %q:\n%s", want, commands)
		}
	}
	if strings.Contains(commands, "192.0.2.3") {
		t.Errorf("unchanged switch must not appear:\n%s", commands)
	}

	rollback := formatRollback(plan.Switches[0])
	if !strings.Contains(rollback, "nv set interface swp48 bridge domain br_default access 3302") {
		t.Errorf("rollback:\n%s", rollback)
	}
}

func TestBuildPlanRejectsVLANNotInBridge(t *testing.T) {
	target := Target{Mode: ModeTrunk, VLANs: []int{3301, 3999}}
	rows, snapshots := buildTestRows(PortState{Mode: ModeNone}, PortState{Mode: ModeNone}, &target)

	_, err := buildPlan(rows, snapshots, target, 1)
	if err == nil || !strings.Contains(err.Error(), "VLAN 3999 not in br_default") {
		t.Errorf("err = %v", err)
	}
}

func TestParseArgs(t *testing.T) {
	tests := []struct {
		args       []string
		wantAction Action
		wantErr    error
	}{
		{args: []string{"gpu-1"}, wantAction: ActionQuery},
		{args: []string{"-mode", "access", "-vlan", "3301", "--print", "gpu-1"}, wantAction: ActionPrint},
		{args: []string{"-mode", "trunk", "-vlan", "3301-3303", "--apply", "-yes", "gpu-1"}, wantAction: ActionApply},
		{args: []string{"-f", "nodes.txt"}, wantAction: ActionQuery},
		{args: []string{}, wantErr: errUsage},
		{args: []string{"-mode", "access", "gpu-1"}, wantErr: errUsage},
		{args: []string{"-mode", "access", "-vlan", "3301", "gpu-1"}, wantErr: errUsage},
		{args: []string{"-mode", "access", "-vlan", "3301", "--print", "--apply", "gpu-1"}, wantErr: errUsage},
		{args: []string{"--print", "gpu-1"}, wantErr: errUsage},
		{args: []string{"-mode", "access", "-vlan", "3301", "--print", "-yes", "gpu-1"}, wantErr: errUsage},
		{args: []string{"-mode", "access", "-vlan", "3301,3302", "--print", "gpu-1"}, wantErr: errUsage},
	}

	for _, test := range tests {
		opts, err := parseArgs(test.args, io.Discard)
		if test.wantErr != nil {
			if !errors.Is(err, test.wantErr) {
				t.Errorf("%v: err = %v, want %v", test.args, err, test.wantErr)
			}
			continue
		}
		if err != nil || opts.Action != test.wantAction {
			t.Errorf("%v: action = %v, err = %v", test.args, opts.Action, err)
		}
		if opts.ConfigPath != defaultSwitchConfigPath {
			t.Errorf("%v: config = %q", test.args, opts.ConfigPath)
		}
	}
}

func TestHelpHidesDefaultConfigPath(t *testing.T) {
	var help strings.Builder
	_, _ = parseArgs([]string{"-h"}, &help)

	if strings.Contains(help.String(), defaultSwitchConfigPath) || strings.Contains(help.String(), "default") {
		t.Errorf("help must not show defaults:\n%s", help.String())
	}
}
