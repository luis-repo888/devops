// baremetal-vlan 查询并下发裸金属节点所连交换机口的 access/trunk VLAN。
//
// 交换机密码运行时从 networking-generic-switch 的 ini 读取，程序里不保存任何凭据。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
)

const (
	defaultSwitchConfigPath = "/etc/kolla/neutron-server/ml2_conf_genericswitch.ini"
	confirmWord             = "yes"

	exitOK        = 0
	exitProblem   = 1
	exitUsage     = 2
	exitUncertain = 3

	usageText = `usage:
  baremetal-vlan [-config <ini>] [-v] [-f <file>] [node...]
  baremetal-vlan -mode access|trunk -vlan <vlans> --print|--apply [-yes] [-f <file>] [node...]
options must come before node names.
`
)

var (
	errUsage   = errors.New("usage error")
	errNoNodes = errors.New("no node given")
)

// Action 是本次运行要做的事。
type Action string

const (
	ActionQuery Action = "query"
	ActionPrint Action = "print"
	ActionApply Action = "apply"
)

// options 是命令行参数。
type options struct {
	ConfigPath string
	NodeFile   string
	Nodes      []string
	Action     Action
	Target     Target
	AssumeYes  bool
	IsVerbose  bool
}

// inventory 是一次查询得到的全部状态。
type inventory struct {
	Nodes          []string
	Queries        []NodeQuery
	Creds          map[string]SwitchCred
	KnownHostsPath string
	Jobs           []SwitchJob
	Snapshots      map[string]SwitchSnapshot
}

// parseArgs 解析命令行参数；参数组合不合法时打印原因和用法，返回 errUsage。
func parseArgs(args []string, stderr io.Writer) (options, error) {
	flags := flag.NewFlagSet("baremetal-vlan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), usageText)
		flags.PrintDefaults()
	}
	// -config 默认值留空再在下面补上，help 里就不会显示默认路径
	configPath := flags.String("config", "", "switch config file")
	nodeFile := flags.String("f", "", "node list file, one node per line")
	modeText := flags.String("mode", "", "access or trunk")
	vlanSpec := flags.String("vlan", "", "one VLAN for access, or a list like 3301-3305,3310 for trunk")
	isPrint := flags.Bool("print", false, "print the commands only, change nothing")
	isApply := flags.Bool("apply", false, "run the commands and apply them on switches")
	assumeYes := flags.Bool("yes", false, "skip the confirmation of --apply")
	isVerbose := flags.Bool("v", false, "show raw ifquery -c output")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}

	usageError := func(format string, values ...any) (options, error) {
		fmt.Fprintf(stderr, "error: "+format+"\n", values...)
		flags.Usage()
		return options{}, errUsage
	}

	opts := options{
		ConfigPath: *configPath, NodeFile: *nodeFile, Nodes: flags.Args(),
		Action: ActionQuery, AssumeYes: *assumeYes, IsVerbose: *isVerbose,
	}
	if opts.ConfigPath == "" {
		opts.ConfigPath = defaultSwitchConfigPath
	}

	hasTarget := *modeText != "" || *vlanSpec != ""
	switch {
	case !hasTarget && (*isPrint || *isApply):
		return usageError("--print and --apply need -mode and -vlan")
	case hasTarget && (*modeText == "" || *vlanSpec == ""):
		return usageError("-mode and -vlan must be given together")
	case hasTarget && *isPrint == *isApply:
		return usageError("-mode needs exactly one of --print or --apply")
	case *assumeYes && !*isApply:
		return usageError("-yes only works with --apply")
	case len(opts.Nodes) == 0 && opts.NodeFile == "":
		return usageError("no node given")
	}

	if hasTarget {
		target, err := parseTarget(*modeText, *vlanSpec)
		if err != nil {
			return usageError("%v", err)
		}
		opts.Target = target
		opts.Action = ActionPrint
		if *isApply {
			opts.Action = ActionApply
		}
	}

	return opts, nil
}

// loadNodes 合并 -f 文件和命令行里的节点。
func loadNodes(opts options) ([]string, error) {
	var fromFile []string
	if opts.NodeFile != "" {
		content, err := os.ReadFile(opts.NodeFile)
		if err != nil {
			return nil, fmt.Errorf("read node file: %w", err)
		}
		fromFile = parseNodeFile(string(content))
	}

	nodes := mergeNodes(fromFile, opts.Nodes)
	if len(nodes) == 0 {
		return nil, errNoNodes
	}

	return nodes, nil
}

// collectInventory 读配置、查 OpenStack、并发查交换机，得到当前全部状态。
func collectInventory(opts options, nodes []string) (inventory, error) {
	creds, err := loadSwitchCreds(opts.ConfigPath)
	if err != nil {
		return inventory{}, err
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return inventory{}, fmt.Errorf("find home directory: %w", err)
	}
	knownHostsPath := filepath.Join(homeDir, ".ssh", "known_hosts")
	if _, err := os.Stat(knownHostsPath); err != nil {
		return inventory{}, fmt.Errorf("known_hosts not available: %w", err)
	}

	nodeRecords, portRecords, err := fetchInventory(context.Background())
	if err != nil {
		return inventory{}, err
	}

	queries := resolveNodes(nodes, nodeRecords, portRecords)
	jobs := groupBySwitch(queries, creds)
	return inventory{
		Nodes: nodes, Queries: queries, Creds: creds, KnownHostsPath: knownHostsPath,
		Jobs: jobs, Snapshots: queryAllSwitches(jobs, knownHostsPath),
	}, nil
}

// reportMissingLLDP 提示缺 LLDP 信息、被跳过的网卡。
func reportMissingLLDP(queries []NodeQuery, stderr io.Writer) {
	for _, query := range queries {
		if query.MissingCount > 0 {
			fmt.Fprintf(stderr, "warning: node %s: %d port(s) have no LLDP info, skipped\n", query.Input, query.MissingCount)
		}
	}
}

// printProblems 把错误逐条写到 stderr。
func printProblems(rows []PortRow, stderr io.Writer) {
	for _, problem := range collectProblems(rows) {
		fmt.Fprintln(stderr, "error:", problem)
	}
}

// hasNonOK 判断结果里有没有非 OK 的行。
func hasNonOK(rows []PortRow) bool {
	for _, row := range rows {
		if row.Status != StatusOK {
			return true
		}
	}

	return false
}

func runQuery(inv inventory, opts options, stdout io.Writer, stderr io.Writer) int {
	rows := buildRows(inv.Queries, inv.Creds, inv.Snapshots, nil)
	fmt.Fprint(stdout, formatTable(rows, len(inv.Nodes), opts.IsVerbose))
	printProblems(rows, stderr)

	if hasNonOK(rows) {
		return exitProblem
	}
	return exitOK
}

// preparePlan 生成下发计划并输出批量说明；没有可改的口时返回 false 和退出码。
func preparePlan(inv inventory, opts options, stdout io.Writer, stderr io.Writer) (Plan, bool, int) {
	rows := buildRows(inv.Queries, inv.Creds, inv.Snapshots, &opts.Target)
	plan, err := buildPlan(rows, inv.Snapshots, opts.Target, len(inv.Nodes))
	if err != nil {
		fmt.Fprintln(stderr, "error: refuse to change anything:", err)
		return Plan{}, false, exitProblem
	}

	fmt.Fprint(stdout, formatNotice(plan))
	exitCode := exitOK
	if len(plan.Skipped) > 0 {
		exitCode = exitProblem
	}
	if plan.ChangeCount() == 0 {
		fmt.Fprintf(stdout, "所有可处理的口都已是 %s，无需修改\n", opts.Target)
		return plan, false, exitCode
	}

	return plan, true, exitCode
}

func runPrint(inv inventory, opts options, stdout io.Writer, stderr io.Writer) int {
	plan, hasChanges, exitCode := preparePlan(inv, opts, stdout, stderr)
	if !hasChanges {
		return exitCode
	}

	fmt.Fprint(stdout, "\n"+formatCommands(plan))
	fmt.Fprintf(stdout, "\n执行完后运行 baremetal-vlan %s 确认 STATUS 为 OK\n", strings.Join(inv.Nodes, " "))
	return exitCode
}

// confirm 等待用户输入 yes；stdin 不是终端时不执行，防止被管道误触发。
func confirm(stdin io.Reader, stdout io.Writer, plan Plan) bool {
	if file, isFile := stdin.(*os.File); isFile {
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			fmt.Fprintln(stdout, "stdin 不是终端且没有 -yes，不执行")
			return false
		}
	}

	fmt.Fprintf(stdout, "确认对以上 %d 个口下发 %s？输入 yes 继续：", plan.ChangeCount(), plan.Target)
	answer, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && answer == "" {
		return false
	}

	return strings.TrimSpace(answer) == confirmWord
}

// watchInterrupt 在下发期间接管 Ctrl-C：第一次只请求停止，当前交换机做完再停；第二次强制退出。
func watchInterrupt(stderr io.Writer) (func() bool, func()) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	var isRequested atomic.Bool
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-signals:
				if isRequested.Swap(true) {
					fmt.Fprintln(stderr, "error: forced exit during apply, switch state unknown, check manually")
					os.Exit(exitUncertain)
				}
				fmt.Fprintln(stderr, "收到中断：当前交换机处理完后停止，再按一次强制退出")
			case <-done:
				return
			}
		}
	}()

	stop := func() {
		signal.Stop(signals)
		close(done)
	}
	return isRequested.Load, stop
}

// applyAll 逐台交换机下发，出错或收到中断就停，返回每台的结果（未处理的为 nil）。
func applyAll(plan Plan, knownHostsPath string, stdout io.Writer, stderr io.Writer) []*ApplyResult {
	results := make([]*ApplyResult, len(plan.Switches))
	isStopRequested, stopWatching := watchInterrupt(stderr)
	defer stopWatching()

	for i, switchPlan := range plan.Switches {
		if isStopRequested() {
			break
		}

		result := applySwitchPlan(switchPlan, plan.Target, knownHostsPath, stdout)
		results[i] = &result
		if result.Outcome == ApplySucceeded {
			continue
		}

		fmt.Fprintln(stderr, "error:", result.Err)
		if result.IsApplied {
			fmt.Fprint(stdout, "\n回滚命令（不会自动执行，确认需要时手动执行）：\n"+formatRollback(switchPlan))
		}
		break
	}

	return results
}

// formatApplySummary 输出每台交换机的处理结果，返回最终退出码。
func formatApplySummary(plan Plan, results []*ApplyResult) (string, int) {
	var summary strings.Builder
	exitCode := exitOK

	summary.WriteString("\n下发结果：\n")
	for i, switchPlan := range plan.Switches {
		label := switchLabel(strings.Join(switchPlan.Names, ","), switchPlan.Cred)
		result := results[i]
		switch {
		case result == nil:
			fmt.Fprintf(&summary, "  %s: 未处理\n", label)
			exitCode = max(exitCode, exitProblem)
		case result.Outcome == ApplySucceeded:
			fmt.Fprintf(&summary, "  %s: 已修改并验证通过\n", label)
		case result.Outcome == ApplyFailed:
			fmt.Fprintf(&summary, "  %s: 失败\n", label)
			exitCode = max(exitCode, exitProblem)
		default:
			fmt.Fprintf(&summary, "  %s: 状态不确定，需人工检查\n", label)
			exitCode = exitUncertain
		}
	}

	return summary.String(), exitCode
}

func runApply(inv inventory, opts options, stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
	plan, hasChanges, exitCode := preparePlan(inv, opts, stdout, stderr)
	if !hasChanges {
		return exitCode
	}

	fmt.Fprint(stdout, "\n计划执行的命令：\n"+formatCommands(plan)+"\n")
	if !opts.AssumeYes && !confirm(stdin, stdout, plan) {
		fmt.Fprintln(stdout, "已取消，未做任何修改")
		return exitProblem
	}

	results := applyAll(plan, inv.KnownHostsPath, stdout, stderr)

	// 重新查询全部交换机，给出改完后的结果表
	snapshots := queryAllSwitches(inv.Jobs, inv.KnownHostsPath)
	rows := buildRows(inv.Queries, inv.Creds, snapshots, &opts.Target)
	fmt.Fprint(stdout, "\n"+formatTable(rows, len(inv.Nodes), opts.IsVerbose))
	printProblems(rows, stderr)

	summary, applyExitCode := formatApplySummary(plan, results)
	fmt.Fprint(stdout, summary)

	exitCode = max(exitCode, applyExitCode)
	if exitCode == exitOK && hasNonOK(rows) {
		exitCode = exitProblem
	}
	return exitCode
}

func run(args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
	opts, err := parseArgs(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}

	nodes, err := loadNodes(opts)
	if errors.Is(err, errNoNodes) {
		fmt.Fprint(stderr, "error: no node given\n"+usageText)
		return exitUsage
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitProblem
	}

	inv, err := collectInventory(opts, nodes)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitProblem
	}
	reportMissingLLDP(inv.Queries, stderr)

	switch opts.Action {
	case ActionPrint:
		return runPrint(inv, opts, stdout, stderr)
	case ActionApply:
		return runApply(inv, opts, stdin, stdout, stderr)
	default:
		return runQuery(inv, opts, stdout, stderr)
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
