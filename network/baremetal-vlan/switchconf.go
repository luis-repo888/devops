package main

import (
	"fmt"
	"net"
	"os"
	"strings"
)

const (
	// genericswitch 的段名格式是 [genericswitch:<交换机名>]，交换机名与 LLDP 上报的 switch_info 一致
	switchSectionPrefix = "genericswitch:"
	defaultSSHPort      = "22"
)

// SwitchCred 是一台交换机的登录信息，来自 networking-generic-switch 的 ini。
type SwitchCred struct {
	IP       string
	Port     string
	Username string
	Password string
}

// Address 返回 ip:port，同一台物理交换机的地址相同。
func (cred SwitchCred) Address() string {
	return net.JoinHostPort(cred.IP, cred.Port)
}

// loadSwitchCreds 读取 ini 文件并解析出全部交换机的登录信息。
func loadSwitchCreds(path string) (map[string]SwitchCred, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read switch config: %w", err)
	}

	return parseSwitchCreds(string(content)), nil
}

// parseSwitchCreds 解析 ini 文本，返回 交换机名 → 登录信息。
// 只做最简单的 key = value 解析，不处理插值和引号：密码里的 %、@、! 等字符原样保留。
func parseSwitchCreds(text string) map[string]SwitchCred {
	creds := make(map[string]SwitchCred)
	currentSwitch := ""

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}

		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			// 非交换机段（如 [DEFAULT]）里的键不能算到上一台交换机头上
			currentSwitch = ""
			if strings.HasPrefix(section, switchSectionPrefix) {
				currentSwitch = strings.TrimPrefix(section, switchSectionPrefix)
				creds[currentSwitch] = SwitchCred{Port: defaultSSHPort}
			}
			continue
		}

		if currentSwitch == "" {
			continue
		}

		key, value, hasSeparator := strings.Cut(line, "=")
		if !hasSeparator {
			continue
		}

		cred := creds[currentSwitch]
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "ip":
			cred.IP = value
		case "port":
			cred.Port = value
		case "username":
			cred.Username = value
		case "password":
			cred.Password = value
		}
		creds[currentSwitch] = cred
	}

	return creds
}
