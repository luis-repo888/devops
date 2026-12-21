package main

import "testing"

const sampleSwitchConfig = `[DEFAULT]
password = default-should-not-leak

[genericswitch:rack-1-leaf-3]
device_type = netmiko_mellanox_mlnxos
ip = 192.0.2.70
username = ironic
password=fake%pw@!x=y
ngs_max_connections = 3

# 名字包含上一段的名字，原脚本 awk 子串匹配会串段
[genericswitch:rack-1-rsc-leaf-3]
ip = 192.0.2.70
port = 2222
username = ironic
password = other

[ml2]
password = ml2-should-not-leak
`

func TestParseSwitchCreds(t *testing.T) {
	creds := parseSwitchCreds(sampleSwitchConfig)

	if len(creds) != 2 {
		t.Fatalf("got %d switches, want 2: %+v", len(creds), creds)
	}

	tests := []struct {
		name string
		want SwitchCred
	}{
		{"rack-1-leaf-3", SwitchCred{IP: "192.0.2.70", Port: "22", Username: "ironic", Password: "fake%pw@!x=y"}},
		{"rack-1-rsc-leaf-3", SwitchCred{IP: "192.0.2.70", Port: "2222", Username: "ironic", Password: "other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := creds[tt.name]
			if !found {
				t.Fatalf("switch %s not found", tt.name)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
