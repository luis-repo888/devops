package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	flagPVID     = "PVID"
	flagUntagged = "Egress Untagged"
	checkFailTag = "[fail]"
)

// PortState 是一个口在内核里实际生效的 VLAN 配置。
// access：VLANs 只有一个，Native 为 0；trunk：VLANs 是 tagged 列表，Native 是 PVID（0 表示没有）。
type PortState struct {
	Mode   Mode
	VLANs  []int
	Native int
}

// bridgeVLANEntry 对应 bridge -j vlan show 里的一个 VLAN 或 VLAN 区间。
type bridgeVLANEntry struct {
	VLAN    int      `json:"vlan"`
	VLANEnd int      `json:"vlanEnd"`
	Flags   []string `json:"flags"`
}

// bridgeVLANInterface 对应 bridge -j vlan show 里的一个接口。
type bridgeVLANInterface struct {
	Ifname string            `json:"ifname"`
	VLANs  []bridgeVLANEntry `json:"vlans"`
}

// Describe 返回结果表 VLAN 列的文本。
func (state PortState) Describe() string {
	switch state.Mode {
	case ModeAccess:
		return formatVLANList(state.VLANs)
	case ModeTrunk:
		text := formatVLANList(state.VLANs)
		if text == "" {
			text = "-"
		}
		if state.Native != 0 {
			text += " native=" + strconv.Itoa(state.Native)
		}
		return text
	default:
		return "-"
	}
}

// Equal 判断两个状态是否相同，用于检查同一节点各口是否一致。
func (state PortState) Equal(other PortState) bool {
	return state.Mode == other.Mode && state.Native == other.Native && slices.Equal(state.VLANs, other.VLANs)
}

// parseBridgeVLANs 解析 bridge -j vlan show，返回 接口名 → VLAN 条目。
func parseBridgeVLANs(raw []byte) (map[string][]bridgeVLANEntry, error) {
	var interfaces []bridgeVLANInterface
	if err := json.Unmarshal(raw, &interfaces); err != nil {
		return nil, fmt.Errorf("parse bridge vlan output: %w", err)
	}

	entriesByInterface := make(map[string][]bridgeVLANEntry, len(interfaces))
	for _, iface := range interfaces {
		entriesByInterface[iface.Ifname] = append(entriesByInterface[iface.Ifname], iface.VLANs...)
	}

	return entriesByInterface, nil
}

// entryRange 返回条目覆盖的起止 VLAN；没有 vlanEnd 时是单个 VLAN。
func entryRange(entry bridgeVLANEntry) (int, int) {
	if entry.VLANEnd > entry.VLAN {
		return entry.VLAN, entry.VLANEnd
	}

	return entry.VLAN, entry.VLAN
}

// expandVLANs 返回条目覆盖的全部 VLAN，排好序去重。
func expandVLANs(entries []bridgeVLANEntry) []int {
	var vlans []int

	for _, entry := range entries {
		start, end := entryRange(entry)
		for vlan := start; vlan <= end; vlan++ {
			vlans = append(vlans, vlan)
		}
	}

	slices.Sort(vlans)
	return slices.Compact(vlans)
}

// derivePortState 从内核 VLAN 条目推出口的模式和 VLAN。
// 只有一个 VLAN 且是 PVID untagged 的是 access，其余有 VLAN 的都按 trunk 处理。
func derivePortState(entries []bridgeVLANEntry) PortState {
	if len(entries) == 0 {
		return PortState{Mode: ModeNone}
	}

	var tagged []int
	native := 0
	for _, entry := range entries {
		isPVID := slices.Contains(entry.Flags, flagPVID)
		isUntagged := slices.Contains(entry.Flags, flagUntagged)
		start, end := entryRange(entry)

		for vlan := start; vlan <= end; vlan++ {
			if isPVID {
				native = vlan
			}
			if !isUntagged {
				tagged = append(tagged, vlan)
			}
		}
	}
	slices.Sort(tagged)
	tagged = slices.Compact(tagged)

	if len(tagged) == 0 && native != 0 && len(expandVLANs(entries)) == 1 {
		return PortState{Mode: ModeAccess, VLANs: []int{native}}
	}

	return PortState{Mode: ModeTrunk, VLANs: tagged, Native: native}
}

// splitIfqueryStanzas 把 ifquery 输出按接口拆开，返回 接口名 → 该接口的输出段。
func splitIfqueryStanzas(output string) map[string]string {
	stanzas := make(map[string]string)

	for _, block := range strings.Split(output, "\n\n") {
		block = strings.Trim(block, "\n")
		if block == "" {
			continue
		}

		for _, line := range strings.Split(block, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "iface" {
				stanzas[fields[1]] = block
				break
			}
		}
	}

	return stanzas
}

// hasCheckFailure 判断 ifquery -c 的一段输出里有没有 [fail]。
func hasCheckFailure(stanza string) bool {
	return strings.Contains(stanza, checkFailTag)
}

// matchesTarget 判断口的实际状态是否等于目标；trunk 的 native 继承 bridge，不参与比较。
func matchesTarget(state PortState, target Target) bool {
	if state.Mode != target.Mode {
		return false
	}

	return slices.Equal(state.VLANs, target.VLANs)
}
