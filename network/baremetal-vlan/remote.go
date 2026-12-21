package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	sshConnectTimeout = 10 * time.Second
	sshLoginTimeout   = 30 * time.Second

	// 远端命令都在交换机侧包 timeout：SSH 断开后远端进程不会自己退出，nv 是 Python，残留会一直吃 CPU
	remoteShortTimeout   = 30 * time.Second
	remoteIfqueryTimeout = 60 * time.Second
	remoteApplyTimeout   = 120 * time.Second
	// 本地截止时间比远端 timeout 多留一点，让远端先超时退出并返回输出
	localDeadlineGrace = 10 * time.Second
	// coreutils timeout 杀掉命令后的退出码
	timeoutExitStatus = 124

	timeoutPath = "/usr/bin/timeout"
	bridgePath  = "/sbin/bridge"
	ifqueryPath = "/usr/sbin/ifquery"
	nvPath      = "/usr/bin/nv"
	bridgeName  = "br_default"
)

// Cumulus 端口名：swp48，拆分口为 swp1s0
var portNamePattern = regexp.MustCompile(`^swp[0-9]+(s[0-9]+)?$`)

// RemoteCommand 是一条白名单内的远端命令及其时限。
type RemoteCommand struct {
	Line    string
	Timeout time.Duration
}

// validatePort 校验端口名，防止异常数据被拼进远端命令。
func validatePort(port string) error {
	if !portNamePattern.MatchString(port) {
		return fmt.Errorf("invalid port name %q", port)
	}

	return nil
}

// nvUnsetArgs 返回清除口在 br_default 上 VLAN 配置的 nv 参数，与 NGS trunk 驱动一致。
func nvUnsetArgs(port string) []string {
	return []string{"unset", "interface", port, "bridge", "domain", bridgeName}
}

// nvSetArgs 返回按目标设置口 VLAN 的 nv 参数；VLAN 文本由整数重新生成，只含数字、逗号和横线。
func nvSetArgs(port string, target Target) []string {
	keyword := "access"
	if target.Mode == ModeTrunk {
		keyword = "vlan"
	}

	return []string{"set", "interface", port, "bridge", "domain", bridgeName, keyword, formatVLANList(target.VLANs)}
}

// nvConfigArgs 返回 nv config 子命令的参数。
func nvConfigArgs(subcommand ...string) []string {
	return append([]string{"config"}, subcommand...)
}

// humanNvCommand 返回给人看、可直接执行的 nv 命令。
func humanNvCommand(args []string) string {
	return "nv " + strings.Join(args, " ")
}

// newRemoteCommand 给命令加上远端 timeout。
func newRemoteCommand(timeout time.Duration, args ...string) RemoteCommand {
	seconds := strconv.Itoa(int(timeout.Seconds()))
	line := timeoutPath + " " + seconds + " " + strings.Join(args, " ")
	return RemoteCommand{Line: line, Timeout: timeout}
}

// remoteNvCommand 返回加了远端 timeout 的 nv 命令；端口名在 nv 参数里，调用前须已校验。
func remoteNvCommand(timeout time.Duration, args []string) RemoteCommand {
	return newRemoteCommand(timeout, append([]string{nvPath}, args...)...)
}

// bridgeVLANShowCommand 查询内核里全部接口的 VLAN，只读。
func bridgeVLANShowCommand() RemoteCommand {
	return newRemoteCommand(remoteShortTimeout, bridgePath, "-j", "vlan", "show")
}

// ifqueryCheckCommand 比对配置文件和运行态，只读。
func ifqueryCheckCommand(ports []string) (RemoteCommand, error) {
	if len(ports) == 0 {
		return RemoteCommand{}, errors.New("no ports to query")
	}
	for _, port := range ports {
		if err := validatePort(port); err != nil {
			return RemoteCommand{}, err
		}
	}

	args := append([]string{ifqueryPath, "-c"}, ports...)
	return newRemoteCommand(remoteIfqueryTimeout, args...), nil
}

// hostKeyAlgorithmsFor 把 known_hosts 里的 key 类型换成握手时可协商的算法名。
func hostKeyAlgorithmsFor(keyType string) []string {
	// RSA key 在新版 OpenSSH 上用 SHA-2 签名算法协商，算法名与 key 类型不同
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}

	return []string{keyType}
}

// newHostKeyCallback 基于 known_hosts 构造 host key 校验，并返回该主机已知的 key 算法。
// 只协商已知类型的 key：否则服务端先给 ed25519 而文件里只记了 ecdsa 时，会被误判为 key 不匹配。
func newHostKeyCallback(knownHostsPath string, address string) (ssh.HostKeyCallback, []string, error) {
	callback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, nil, fmt.Errorf("load known_hosts: %w", err)
	}

	// 用一个随机生成的 key 去查，校验必然失败，失败信息里带着该主机已登记的全部 key
	probePublicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate probe key: %w", err)
	}
	probeKey, err := ssh.NewPublicKey(probePublicKey)
	if err != nil {
		return nil, nil, fmt.Errorf("wrap probe key: %w", err)
	}

	remoteAddr, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("parse switch address %s: %w", address, err)
	}

	var keyErr *knownhosts.KeyError
	if !errors.As(callback(address, remoteAddr, probeKey), &keyErr) || len(keyErr.Want) == 0 {
		host, _, _ := net.SplitHostPort(address)
		return nil, nil, fmt.Errorf("host key of %s not in %s, refuse to connect; verify manually: ssh-keyscan -t ecdsa %s | ssh-keygen -lf -",
			address, knownHostsPath, host)
	}

	var algorithms []string
	for _, known := range keyErr.Want {
		algorithms = append(algorithms, hostKeyAlgorithmsFor(known.Key.Type())...)
	}

	return callback, algorithms, nil
}

// closeQuietly 关闭 SSH 资源：结束后出现的 EOF 和重复关闭属于正常现象，其他错误只告警。
func closeQuietly(closer io.Closer, address string) {
	err := closer.Close()
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return
	}

	fmt.Fprintf(os.Stderr, "warning: close connection to %s: %v\n", address, err)
}

// describeLoginError 把握手和认证错误翻译成可操作的提示。
func describeLoginError(address string, err error) error {
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
		return fmt.Errorf("host key of %s does not match known_hosts (possible impersonation or switch reinstall), verify manually: %w", address, err)
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return fmt.Errorf("authentication failed for %s, check username/password in switch config: %w", address, err)
	}

	return fmt.Errorf("ssh login %s: %w", address, err)
}

// dialSwitch 用密码登录交换机，并严格按 known_hosts 校验 host key；认证只尝试一次。
func dialSwitch(cred SwitchCred, knownHostsPath string) (*ssh.Client, net.Conn, error) {
	address := cred.Address()
	hostKeyCallback, hostKeyAlgorithms, err := newHostKeyCallback(knownHostsPath, address)
	if err != nil {
		return nil, nil, err
	}

	// 交换机 sshd 走 PAM 时只开 keyboard-interactive，所以两种密码认证都要提供
	answerWithPassword := func(_, _ string, questions []string, _ []bool) ([]string, error) {
		answers := make([]string, len(questions))
		for i := range answers {
			answers[i] = cred.Password
		}
		return answers, nil
	}
	config := &ssh.ClientConfig{
		User:              cred.Username,
		Auth:              []ssh.AuthMethod{ssh.Password(cred.Password), ssh.KeyboardInteractive(answerWithPassword)},
		HostKeyCallback:   hostKeyCallback,
		HostKeyAlgorithms: hostKeyAlgorithms,
		Timeout:           sshConnectTimeout,
	}

	conn, err := net.DialTimeout("tcp", address, sshConnectTimeout)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s: %w", address, err)
	}

	if err := conn.SetDeadline(time.Now().Add(sshLoginTimeout)); err != nil {
		closeQuietly(conn, address)
		return nil, nil, fmt.Errorf("set deadline for %s: %w", address, err)
	}

	// NewClientConn 失败时会自己关闭 conn；成功后 conn 由 client 负责关闭
	clientConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		return nil, nil, describeLoginError(address, err)
	}

	return ssh.NewClient(clientConn, channels, requests), conn, nil
}

// runRemote 在已登录的连接上开一个会话执行一条命令，返回合并后的输出。
// 远端非 0 退出时同时返回输出和错误，由调用方决定是否可以接受。
func runRemote(client *ssh.Client, conn net.Conn, command RemoteCommand) (string, error) {
	if err := conn.SetDeadline(time.Now().Add(command.Timeout + localDeadlineGrace)); err != nil {
		return "", fmt.Errorf("set deadline: %w", err)
	}

	session, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("open session: %w", err)
	}
	defer closeQuietly(session, "session")

	output, err := session.CombinedOutput(command.Line)
	if err != nil {
		return string(output), fmt.Errorf("run %q: %w", command.Line, err)
	}

	return string(output), nil
}

// isUncertainError 判断错误是否意味着远端状态不确定：远端 timeout 杀掉了命令，或连接断开。
// 只有远端正常执行完并返回非 0（如 nv 报错）时，才确定命令没有生效。
func isUncertainError(err error) bool {
	if err == nil {
		return false
	}

	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus() == timeoutExitStatus
	}

	return true
}
