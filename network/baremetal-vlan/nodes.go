package main

import "strings"

// parseNodeFile 解析节点列表文件：每行一个节点，忽略空行和 # 注释。
func parseNodeFile(content string) []string {
	var nodes []string

	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		nodes = append(nodes, line)
	}

	return nodes
}

// mergeNodes 合并文件和命令行里的节点，去重并保持首次出现的顺序。
func mergeNodes(fromFile []string, fromArgs []string) []string {
	var merged []string
	isSeen := make(map[string]bool)

	for _, node := range append(append([]string(nil), fromFile...), fromArgs...) {
		if isSeen[node] {
			continue
		}
		isSeen[node] = true
		merged = append(merged, node)
	}

	return merged
}
