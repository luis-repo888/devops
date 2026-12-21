package main

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Mode 是交换机口的 VLAN 模式。
type Mode string

const (
	ModeAccess Mode = "access"
	ModeTrunk  Mode = "trunk"
	ModeNone   Mode = "none"

	minVLAN = 1
	maxVLAN = 4094
)

// Target 是要下发的目标配置。
type Target struct {
	Mode  Mode
	VLANs []int
}

// parseTarget 解析 -mode 和 -vlan。
func parseTarget(modeText string, vlanSpec string) (Target, error) {
	mode := Mode(modeText)
	if mode != ModeAccess && mode != ModeTrunk {
		return Target{}, fmt.Errorf("invalid -mode %q, want access or trunk", modeText)
	}

	vlans, err := parseVLANList(vlanSpec)
	if err != nil {
		return Target{}, err
	}

	target := Target{Mode: mode, VLANs: vlans}
	if err := validateTarget(target); err != nil {
		return Target{}, err
	}

	return target, nil
}

// validateTarget 检查目标配置是否合法。
func validateTarget(target Target) error {
	if len(target.VLANs) == 0 {
		return errors.New("no VLAN given")
	}
	if target.Mode == ModeAccess && len(target.VLANs) != 1 {
		return fmt.Errorf("access mode takes exactly one VLAN, got %s", formatVLANList(target.VLANs))
	}
	if target.Mode != ModeAccess && target.Mode != ModeTrunk {
		return fmt.Errorf("invalid mode %q", target.Mode)
	}

	for _, vlan := range target.VLANs {
		if vlan < minVLAN || vlan > maxVLAN {
			return fmt.Errorf("VLAN %d out of range %d-%d", vlan, minVLAN, maxVLAN)
		}
	}

	return nil
}

// parseVLANNumber 解析单个 VLAN 号并检查范围。
func parseVLANNumber(text string) (int, error) {
	vlan, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return 0, fmt.Errorf("invalid VLAN %q", text)
	}
	if vlan < minVLAN || vlan > maxVLAN {
		return 0, fmt.Errorf("VLAN %d out of range %d-%d", vlan, minVLAN, maxVLAN)
	}

	return vlan, nil
}

// parseVLANList 解析 3301-3305,3310 形式的列表，返回排好序、去重后的 VLAN。
func parseVLANList(spec string) ([]int, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, errors.New("no VLAN given")
	}

	var vlans []int
	for _, item := range strings.Split(spec, ",") {
		startText, endText, isRange := strings.Cut(item, "-")

		start, err := parseVLANNumber(startText)
		if err != nil {
			return nil, err
		}
		end := start
		if isRange {
			end, err = parseVLANNumber(endText)
			if err != nil {
				return nil, err
			}
		}
		if end < start {
			return nil, fmt.Errorf("invalid VLAN range %q", item)
		}

		for vlan := start; vlan <= end; vlan++ {
			vlans = append(vlans, vlan)
		}
	}

	slices.Sort(vlans)
	return slices.Compact(vlans), nil
}

// formatVLANList 把 VLAN 列表压缩成 3301-3305,3310 形式；输入须已排序去重。
func formatVLANList(vlans []int) string {
	var parts []string

	for i := 0; i < len(vlans); {
		start := vlans[i]
		end := start
		for i+1 < len(vlans) && vlans[i+1] == end+1 {
			i++
			end = vlans[i]
		}
		i++

		if start == end {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, end))
		}
	}

	return strings.Join(parts, ",")
}

// String 返回 access 3301 / trunk 3301-3305 形式。
func (target Target) String() string {
	return string(target.Mode) + " " + formatVLANList(target.VLANs)
}
