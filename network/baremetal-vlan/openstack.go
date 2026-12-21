package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

const openstackTimeout = 60 * time.Second

// --limit 0 让 CLI 翻完所有分页，节点多时不会漏
var (
	nodeListArgs = []string{"baremetal", "node", "list", "--limit", "0", "-f", "json", "-c", "UUID", "-c", "Name"}
	portListArgs = []string{"baremetal", "port", "list", "--long", "--limit", "0", "-f", "json",
		"-c", "Node UUID", "-c", "Local Link Connection"}
)

// Link 是节点一张网卡通过 LLDP 上报的对端交换机和端口。
type Link struct {
	Switch string
	Port   string
}

// NodeRecord 是 Ironic 里的一个节点。
type NodeRecord struct {
	UUID string `json:"UUID"`
	Name string `json:"Name"`
}

// PortRecord 是 Ironic 里的一个端口；没有 LLDP 信息时 Switch 和 Port 为空。
type PortRecord struct {
	NodeUUID string
	Switch   string
	Port     string
}

// NodeQuery 是一个输入节点的查找结果。
type NodeQuery struct {
	Input        string
	UUID         string
	Links        []Link
	MissingCount int
	Err          error
}

// portRow 对应 openstack baremetal port list --long -f json 的一行。
type portRow struct {
	NodeUUID            string `json:"Node UUID"`
	LocalLinkConnection struct {
		SwitchInfo string `json:"switch_info"`
		PortID     string `json:"port_id"`
	} `json:"Local Link Connection"`
}

// runOpenstack 执行一次 openstack CLI，失败时带上 CLI 自己的错误输出。
func runOpenstack(ctx context.Context, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, openstackTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "openstack", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("openstack %s: %w: %s (is admin-openrc sourced?)",
			strings.Join(args[:3], " "), err, strings.TrimSpace(stderr.String()))
	}

	return output, nil
}

// fetchInventory 并发调两次 openstack CLI，取回全部节点和端口。
func fetchInventory(ctx context.Context) ([]NodeRecord, []PortRecord, error) {
	var nodeOutput, portOutput []byte
	var nodeErr, portErr error
	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		nodeOutput, nodeErr = runOpenstack(ctx, nodeListArgs)
	}()
	go func() {
		defer wg.Done()
		portOutput, portErr = runOpenstack(ctx, portListArgs)
	}()
	wg.Wait()

	if nodeErr != nil {
		return nil, nil, nodeErr
	}
	if portErr != nil {
		return nil, nil, portErr
	}

	nodes, err := parseNodeList(nodeOutput)
	if err != nil {
		return nil, nil, err
	}
	ports, err := parsePortList(portOutput)
	if err != nil {
		return nil, nil, err
	}

	return nodes, ports, nil
}

// parseNodeList 解析 openstack baremetal node list 的 JSON。
func parseNodeList(raw []byte) ([]NodeRecord, error) {
	var nodes []NodeRecord
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("parse node list: %w", err)
	}

	return nodes, nil
}

// parsePortList 解析 openstack baremetal port list --long 的 JSON。
func parsePortList(raw []byte) ([]PortRecord, error) {
	var rows []portRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("parse port list: %w", err)
	}

	ports := make([]PortRecord, 0, len(rows))
	for _, row := range rows {
		ports = append(ports, PortRecord{
			NodeUUID: row.NodeUUID,
			Switch:   row.LocalLinkConnection.SwitchInfo,
			Port:     row.LocalLinkConnection.PortID,
		})
	}

	return ports, nil
}

// findNode 按 UUID 或名字找节点。
func findNode(input string, nodes []NodeRecord) (NodeRecord, bool) {
	for _, node := range nodes {
		if node.UUID == input || node.Name == input {
			return node, true
		}
	}

	return NodeRecord{}, false
}

// resolveNodes 把输入的节点名或 UUID 对应到端口，结果顺序与输入一致。
func resolveNodes(inputs []string, nodes []NodeRecord, ports []PortRecord) []NodeQuery {
	queries := make([]NodeQuery, 0, len(inputs))

	for _, input := range inputs {
		query := NodeQuery{Input: input}
		node, isFound := findNode(input, nodes)
		if !isFound {
			query.Err = fmt.Errorf("node %s not found", input)
			queries = append(queries, query)
			continue
		}
		query.UUID = node.UUID

		for _, port := range ports {
			if port.NodeUUID != node.UUID {
				continue
			}
			// 没接线或 LLDP 没上报时这两个字段为空
			if port.Switch == "" || port.Port == "" {
				query.MissingCount++
				continue
			}
			query.Links = append(query.Links, Link{Switch: port.Switch, Port: port.Port})
		}

		slices.SortFunc(query.Links, func(a, b Link) int {
			return strings.Compare(a.Switch+" "+a.Port, b.Switch+" "+b.Port)
		})
		if len(query.Links) == 0 {
			query.Err = fmt.Errorf("node %s: no port with LLDP info", input)
		}
		queries = append(queries, query)
	}

	return queries
}
