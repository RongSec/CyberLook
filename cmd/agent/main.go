package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	// 内嵌 IANA 时区库：节点镜像不再需要装 tzdata 包（省掉一次 apt 下载，
	// 也让镜像能跑在没有 tzdata 的极简 base 上）。TZ=Asia/Shanghai 依然生效。
	_ "time/tzdata"

	"asset-platform/internal/agentver"
	"asset-platform/internal/scanner"
	"github.com/RongSec/CyberLook-Scan/portscan"
)

var (
	serverURL = flag.String("server", "", "中心服务地址，如 http://10.1.1.1:8080")
	nodeName  = flag.String("name", "", "节点名称（唯一）")
	token     = flag.String("token", "default-token", "注册 token")
)

var nodeID uint

// linkIntercepted 链路自检发现的"被代答端口"（对不存在的地址也返回连接成功）。
// 这些端口在本节点上扫出来的"开放"是假的，扫描时直接跳过。
var linkIntercepted []int

// 队列运行期统计（只用于终端里那行"人要看"的进度，不参与上报）
var (
	statUnitsDone int64 // 已完成单元数
	statUnitsOpen int64 // 其中扫到开放端口的单元数
	statWebFound  int64 // 其中识别出 Web 服务的单元数
)

// scanTask 服务端任务配置
type scanTask struct {
	ID        uint   `json:"id"`
	Name      string `json:"name"`
	IPRanges  string `json:"ipRanges"`
	PortMode  string `json:"portMode"`
	Ports     string `json:"ports"`
	Modules   string `json:"modules"`
	Finger    string `json:"finger"`
	Thread    int    `json:"thread"`
	Timeout   int    `json:"timeout"`
	NoPing    bool   `json:"noPing"`
	NoSmart   bool   `json:"noSmart"`
	ExtraArgs string `json:"extraArgs"`
}

// AgentTask 分片任务
type AgentTask struct {
	ID       uint   `json:"id"`
	TaskID   uint   `json:"taskId"`
	NodeName string `json:"nodeName"`
	IPRanges string `json:"ipRanges"`
	Status   string `json:"status"`
	Total    int    `json:"total"`
	Progress int    `json:"progress"`
	Message  string `json:"message"` // "cleanup:[...]" = 清理审计库的 project
}

type nodeConf struct {
	Timeout     int `json:"timeout"`
	Concurrency int `json:"concurrency"`
}

type taskDetail struct {
	AgentTask AgentTask `json:"agentTask"`
	Task      scanTask  `json:"task"`
	NodeConf  nodeConf  `json:"nodeConf"`
}

// ctrlCmd 平台随心跳响应下发的调控指令（**幂等状态投影**，非事件）。
// action: none|pause|resume|limit —— agent 每次心跳把当前全量态应用到引擎句柄：
//   - pause → Controls.Pause()（许可清零，扫描挂起、分片保持占用、进度冻结）
//   - resume/none → Controls.Resume()（none=服务端无调控态；重启后也能解除旧暂停，保证收敛）
//   - limit → SetLimit+SetTimeoutMs（下一个探针即生效）
//
// 引擎句柄未注册（扫描还没进 RunBuiltinPortScan）时 ControlScan 返回 false，
// 无所谓——下一条心跳再投影。取消（cancel）不在这里：走 cancelled 字段既有链路。

// shardRun 运行中分片：取消句柄
type shardRun struct {
	cancel context.CancelFunc
}

var running sync.Map // agentTaskID -> *shardRun

// ringBuf 保存最近 N 行日志，定期上报给中心用于「节点终端」展示
type ringBuf struct {
	mu    sync.Mutex
	lines []string
	max   int
}

func (r *ringBuf) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ln := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			r.lines = append(r.lines, ln)
		}
	}
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
	return len(p), nil
}

func (r *ringBuf) Snapshot() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

var logRing = &ringBuf{max: 300}

// nodeToken 注册时由服务端下发，随每个请求带上用于认证
var nodeToken string

const (
	agentStateFile  = "agent.json"  // {"id":5,"token":"..."}
	legacyTokenFile = "agent.token" // 旧格式：仅 token
)

type agentState struct {
	ID    uint   `json:"id"`
	Token string `json:"token"`
}

// loadNodeToken 读取本地凭据（节点 ID + 长期令牌），
// 有了它重启时无需再次使用一次性加入令牌
func loadNodeToken() {
	if b, err := os.ReadFile(agentStateFile); err == nil {
		var st agentState
		if json.Unmarshal(b, &st) == nil && st.Token != "" {
			nodeToken = st.Token
			if st.ID > 0 {
				nodeID = st.ID
			}
			return
		}
	}
	// 兼容旧版仅存 token 的文件
	if b, err := os.ReadFile(legacyTokenFile); err == nil {
		nodeToken = strings.TrimSpace(string(b))
	}
}

// saveNodeToken 持久化节点 ID 与长期令牌
func saveNodeToken(id uint, tk string) {
	nodeToken = tk
	if id > 0 {
		nodeID = id
	}
	if tk == "" {
		return
	}
	if b, err := json.Marshal(agentState{ID: nodeID, Token: tk}); err == nil {
		_ = os.WriteFile(agentStateFile, b, 0o600)
	}
}

// agentReq 统一的 agent 请求入口（自动带 X-Node-Token）
func agentReq(method, url string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return nil, err
	}
	if nodeToken != "" {
		req.Header.Set("X-Node-Token", nodeToken)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return http.DefaultClient.Do(req)
}

// selfVersion 上报给中心的控制文件版本。
//
// 取值是编译期常量 internal/agentver.Version，与二进制内容、平台版本号都无关：
//   - 不再用运行期 SHA256：server 与 agent 共享 internal 包，服务端改一行代码
//     重新构建，哈希就变，节点被判定"落后"，白下 11MB。旧构建里这条判据还叠了
//     "替换后回滚"，直接演成 32 秒一轮的升级-重启死循环。
//   - 服务端也不再自动下发升级，只做比对与界面提示；什么时候推由人决定。
func selfVersion() string {
	return agentver.Version
}

var myVersion = "unknown"

// selfUpgrade 下载新的控制文件，校验后替换自身并重启
func selfUpgrade(target string) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("[节点] 获取自身路径失败: %v", err)
		return
	}
	tmp := exe + ".new"
	// 用节点自身凭据下载（一次性加入令牌早已过期）；
	// 必须带 arch，否则 ARM64 节点会拿到 amd64 二进制
	dlURL := fmt.Sprintf("%s/api/nodes/agent-binary?os=%s&arch=%s&nodeId=%d",
		*serverURL, runtime.GOOS, runtime.GOARCH, nodeID)
	req, err := http.NewRequest("GET", dlURL, nil)
	if err != nil {
		log.Printf("[节点] 构造下载请求失败: %v", err)
		return
	}
	req.Header.Set("X-Node-Token", nodeToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[节点] 下载新控制文件失败: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		log.Printf("[节点] 下载新控制文件失败: HTTP %d %s", resp.StatusCode, string(body))
		return
	}
	f, err := os.Create(tmp)
	if err != nil {
		log.Printf("[节点] 创建临时文件失败: %v", err)
		return
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		log.Printf("[节点] 写入临时文件失败: %v", err)
		return
	}
	f.Close()

	// 信任 Release（校验二进制可执行：文件非空）
	if fi, err := os.Stat(tmp); err != nil || fi.Size() < 1024 {
		os.Remove(tmp)
		log.Printf("[节点] 下载的控制文件异常（太小）")
		return
	}
	_ = os.Chmod(tmp, 0755)

	// 备份旧文件后原子替换
	_ = os.Remove(exe + ".old")
	_ = os.Rename(exe, exe+".old")
	if err := os.Rename(tmp, exe); err != nil {
		log.Printf("[节点] 替换失败: %v，回滚", err)
		_ = os.Rename(exe+".old", exe)
		return
	}
	log.Printf("[节点] 控制文件已更新 %s -> %s，正在交接重启", myVersion, target)

	// Windows 不支持 syscall.Exec，改用 exec.Command 启动新进程
	if runtime.GOOS == "windows" {
		cmd := exec.Command(exe, os.Args[1:]...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			log.Printf("[节点] 启动新进程失败: %v（watchdog 会拉起）", err)
		} else {
			log.Printf("[节点] 新进程已启动 PID=%d，旧进程退出", cmd.Process.Pid)
		}
		os.Exit(0)
	}

	// Linux/Mac：原子替换当前进程
	if err := syscallExec(exe); err != nil {
		log.Printf("[节点] 重启失败: %v（watchdog 会拉起）", err)
	}
}

// disableProxyTransport agent 只与内网中心通信，必须直连。
// 系统若设置了 HTTP_PROXY/HTTPS_PROXY，DefaultClient 会把内网请求也送去代理，
// 导致心跳/任务请求静默失败（日志里看不到任何报错）。
func disableProxyTransport() {
	http.DefaultTransport = &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        64,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		// ResponseHeaderTimeout：TCP 连上但服务端不回包时会一直挂在 Read 上。
		// 没有它，DefaultClient 无超时 = 心跳/领任务的 goroutine 永久阻塞（内存与 fd 都回不来）。
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	http.DefaultClient.Transport = http.DefaultTransport
	// 总超时兜底：body 读到一半卡住也能断（下载自身升级包时按需覆盖，见 selfUpgrade）
	http.DefaultClient.Timeout = 120 * time.Second
}

func main() {
	disableProxyTransport()
	flag.Parse()
	log.SetOutput(io.MultiWriter(os.Stderr, logRing))
	myVersion = selfVersion()
	loadNodeToken()
	// 审计落库仅 agent 进程启用：config/config.db 与 scope-agent 同目录
	// （下载 exe 到哪、审计库就生成到哪；不可写自动回退 ./config/）
	scanner.EnableAudit()
	// CPU 预算要在起任何 worker 之前定：GOMAXPROCS 收窄后运行时按新值建 P，
	// 之后改只影响调度，不影响已创建的 P 数量（效果打折）。
	applyCPUBudget()
	checkNoFileLimit()
	// nofile 自检给出 fd 预算，智能调速拿它当三堵墙之一，另两堵是 CPU 与内存。
	startAutoTuner(safeInflight)
	// 每 60s 自报 goroutines/heap/rss/fds —— 判断泄漏靠趋势，不靠猜。
	startMetricsLogger()
	// 所有日志带主机名前缀，便于在中心端区分是哪个节点在执行
	if hn, err := os.Hostname(); err == nil && hn != "" {
		log.SetPrefix("[" + hn + "] ")
		log.Printf("[节点] 启动，主机名=%s", hn)
	}
	if *serverURL == "" || *nodeName == "" {
		fmt.Println("用法: scope-agent -server http://中心IP:8080 -name 节点名 [-token xxx]")
		os.Exit(1)
	}
	*serverURL = strings.TrimRight(*serverURL, "/")
	log.Printf("[节点] 扫描引擎：自研（portscan+svcid，进程内执行，无需外部二进制）；审计库=%s", scanner.EngineDBPath())

	// 注册失败自动重试（服务端可能还没就绪）
	for i := 1; i <= 60; i++ {
		if err := register(); err == nil && nodeID > 0 {
			break
		}
		if i < 60 {
			log.Printf("[节点] 注册未成功（第 %d 次），5 秒后重试", i)
			time.Sleep(5 * time.Second)
		}
	}
	if nodeID == 0 {
		log.Fatal("[节点] 注册失败：未能获取节点 ID，退出")
	}
	log.Printf("[节点] 注册成功，节点 ID=%d，中心=%s", nodeID, *serverURL)
	log.Printf("[节点] 已建立唤醒通道，空闲时不轮询（有任务服务端会主动唤醒）")
	linkSelfCheck()

	go heartbeatLoop()
	go streamLoop()   // SSE 长连接：有任务时被唤醒
	go fetchAndRun()  // 启动时拉一次（处理重启前遗留任务/清理指令）
	go queueLoop()    // v0.0.27 IP 租约队列消费循环（任务是否入队由服务端 queue_mode 决定）
	go auditJanitor() // 清理已结束任务的审计库 Project 行（防 config.db 无界增长）

	select {}
}

// ===== v0.0.27 IP 租约队列：agent 侧消费循环 =====
//
// 结构：轮询 /queue-tasks（该节点可消费的在途队列任务）→ 逐个 /claim 原子领取
// 单 IP 单元 → 进程内扫这一个 IP（流式回调照常 postResults）→ 带 ip 的心跳每 2s
// 续租+上报探针读数 → 单元完成发 unitDone 终报 → 立刻领下一个。
// claim 空（队列消费完/暂停/任务收敛）→ 退避 3s 再查。
// 暂停：claim 响应 paused=true 时不领取；在扫单元由 cmd=pause 投影冻结（进度归零）。
// 取消：会话行被 StopTask 置 cancelled → 心跳 cancelled=true → StopScan 停当前单元、
// 退出本轮领取（不再 claim）。
//
// 旧分片通道（fetchAndRun）保持运行：清理指令（cleanup:）与 USE_IP_QUEUE=false
// 的回退任务都还走它，一个版本周期后随分片制一起退役。

type queueTaskRef struct {
	TaskID    uint   `json:"taskId"`
	TaskName  string `json:"taskName"`
	Claimable bool   `json:"claimable"`
	SessionID uint   `json:"sessionId"`
}

type claimResp struct {
	HasUnit bool `json:"hasUnit"`
	Paused  bool `json:"paused"`
	// Units 批量领取结果（v0.0.27.1 起）；老服务端只回 unit，这里做了兜底。
	Units    []claimUnitRef `json:"units"`
	Unit     *claimUnitRef  `json:"unit"`
	Task     scanTask       `json:"task"`
	NodeConf struct {
		Timeout     int `json:"timeout"`
		Concurrency int `json:"concurrency"`
	} `json:"nodeConf"`
	// Cmd 该任务的调控幂等状态（pause/limit）；每轮 claim 都会带回来，
	// 用于在**共享 limiter** 上做 node 级持久投影（不依赖单元心跳恰好 tick 到）。
	Cmd ctrlCmd `json:"cmd"`
}

type ctrlCmd struct {
	Action      string `json:"action"`
	Paused      bool   `json:"paused"`
	Concurrency int    `json:"concurrency"`
	TimeoutMs   int    `json:"timeoutMs"`
	Seq         int64  `json:"seq"` // 单调递增版本号，乱序防护（见 scanner.ApplyTaskCtrl）
}

type claimUnitRef struct {
	IP          string `json:"ip"`
	ProbesTotal int64  `json:"probesTotal"`
	SessionID   uint   `json:"sessionId"`
}

// units 取本次领取到的单元列表（兼容只有 unit 的老服务端）。
func (c *claimResp) unitList() []claimUnitRef {
	if c == nil {
		return nil
	}
	if len(c.Units) > 0 {
		return c.Units
	}
	if c.Unit != nil && c.Unit.IP != "" {
		return []claimUnitRef{*c.Unit}
	}
	return nil
}

// queueUnitConcurrency 节点内并行单元数 K（env QUEUE_UNIT_CONCURRENCY，默认 6，钳制 1..32）。
//
// 为什么需要 K>1：旧实现"领 1 个 → 扫完 → 再领"，每个单元 1 个 IP×100 端口 ≈2.1s
// （受单 IP 内最慢探针的超时支配），节点吞吐被卡在 ~47 pps，/26 段要 9 分钟。
// K 路并行后同样的单 IP 延迟不再是端到端瓶颈，只是租约在途数变多；
// 发包总量由共享限速器（scanner.ScanOptions.Ctrl）统一约束，K 不会放大流量。
func queueUnitConcurrency() int {
	k := 6
	if v := strings.TrimSpace(os.Getenv("QUEUE_UNIT_CONCURRENCY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			k = n
		}
	}
	if k < 1 {
		k = 1
	}
	if k > 32 {
		k = 32
	}
	return k
}

// ===== 队列模式的共享限速器 =====
//
// K 路单元扫描共用一份 *portscan.Controls，键是 **taskID**（不是单元级 projectID）。
// 这样任何单元的心跳都能把 pause/limit 投影到同一句柄上——见 scanner.
// EnsureTaskCtrl / ApplyTaskCtrl 的注释（v0.0.27 实测：按单元键投影时 K>1 下
// limit 打不上，pause 只冻结了正在 tick 的那个单元）。
//
// 生命周期：任务收敛时 scanner.UnregisterTaskCtrl(taskID) 释放，否则会随任务数泄漏。
// timeoutMsOf 任务超时（毫秒）归一：<100 视为旧的"秒"值，0 兜底 1500ms。
// 平台侧 migration 042 已把存量数据换算成毫秒，这里只是防止旧任务/旧客户端再传秒。
func timeoutMsOf(v int) int {
	if v <= 0 {
		return 1500
	}
	if v < 100 {
		v *= 1000
	}
	if v < 50 {
		v = 50
	}
	if v > 30000 {
		v = 30000
	}
	return v
}

func queueLimiter(taskID uint, conc, timeoutMs int) *portscan.Controls {
	// 智能调速开启时以它为准（它已把 fd/CPU/内存三堵墙算进去）；
	// 关闭或未就绪时回落到节点配置的固定并发。两者都要过 clampInflight 兜底。
	if n := autoInflight(); n > 0 {
		conc = n
	}
	return scanner.EnsureTaskCtrl(taskID, clampInflight(conc), timeoutMs)
}

// activeTaskIDs / applyAutoLimit 是给 autotune.go 用的薄封装，
// 让调速器不必直接依赖 scanner 的注册表细节。
func activeTaskIDs() []uint { return scanner.ActiveTaskIDs() }

func applyAutoLimit(taskID uint, n int) {
	if scanner.SetTaskAutoLimit(taskID, n) {
		log.Printf("[队列] 任务 #%d 智能调速：在途上限 → %d", taskID, n)
	}
}

// ===== 本机 fd 上限自检（v0.0.27 假阴性防护）=====
//
// 自研引擎是 connect 扫描：**每个在途探针占一个 socket**。容器默认 nofile=1024 时，
// 一旦在途探针数超过上限，dial 会立刻返回 EMFILE——如果按"连接失败=端口关闭"处理，
// 扫描器就会对外输出"该主机没有开放端口"（假阴性，比慢一百倍更致命）。
// 所以启动时就把"安全在途上限"算出来，并把默认并发钳到安全值。
//
// 规则：
//
//	soft < 2048  → 醒目 WARN，默认并发钳到 soft-256（留 256 个给日志/DB/SSH 等）
//	soft >= 8192 → 默认并发提到 1500（足够跑满 800+ pps）
//	其余          → 默认并发 = min(1500, soft-256)，不低于 200
var safeInflight int = 800

func checkNoFileLimit() {
	soft, err := nofileSoft()
	if err != nil {
		log.Printf("[节点] 警告：读取 RLIMIT_NOFILE 失败（%v），按 nofile=1024 保守处理", err)
		safeInflight = 700
		return
	}
	switch {
	case soft < 2048:
		safeInflight = soft - 256
		if safeInflight < 200 {
			safeInflight = 200
		}
		log.Printf("[节点] ⚠️ nofile=%d，高并发会触发假阴性风险（fd 耗尽的探针会被误判为端口关闭）；"+
			"已将扫描在途上限钳到 %d。生产环境请 `ulimits.nofile: 65535`", soft, safeInflight)
	case soft >= 8192:
		safeInflight = 1500
		log.Printf("[节点] nofile=%d ≥ 8192，扫描在途上限按 %d 运行（足以跑满 800+ pps）", soft, safeInflight)
	default:
		safeInflight = soft - 256
		if safeInflight > 1500 {
			safeInflight = 1500
		}
		log.Printf("[节点] nofile=%d，扫描在途上限按 %d 运行", soft, safeInflight)
	}
}

// clampInflight 把任务/节点配置的并发钳到本机安全在途上限。
func clampInflight(conc int) int {
	if conc <= 0 || conc > safeInflight {
		return safeInflight
	}
	return conc
}

// applyQueueCtrl 把任务级调控投影应用到该任务共享 limiter（幂等 + seq 乱序防护）。
//
// 与旧实现的关键差别：
//   - 键从"进程级单例"改为 taskID —— 每个任务有独立 ctrl，
//     上一个任务的 limit=60 **不会**毒化下一个任务（新任务 EnsureTaskCtrl 建新实例）。
//     所以这里**不再**需要"无调控态时复位到节点默认"那段覆盖式 SetLimit——
//     正是那段覆盖把刚下发的 limit 盖回节点并发值（v0.0.27 实测缺陷）。
//   - 只在任务创建时用节点并发定初值，之后速率只由 seq 推进。
func applyQueueCtrl(taskID uint, c ctrlCmd) {
	if taskID == 0 {
		return
	}
	scanner.ApplyTaskCtrl(taskID, scanner.ScanCtl{
		Action:      c.Action,
		Concurrency: c.Concurrency,
		TimeoutMs:   c.TimeoutMs,
	}, c.Seq)
}

func queueLoop() {
	for {
		consumed := consumeQueue()
		if consumed > 0 {
			continue // 有活就立刻续轮，直到领空
		}
		// 没活：睡 3 秒或被唤醒信号踢醒（SSE wake / 旧通道拉任务也踢）
		select {
		case <-queueWake:
		case <-time.After(3 * time.Second):
		}
	}
}

// queueWake 唤醒队列消费循环（SSE 信号与本机事件共用）。
var queueWake = make(chan struct{}, 1)

// auditJanitor 定期清理审计库：按「保留期 + 容量上限」，在途会话不碰。
//
// 背景：队列模式下每个 IP 单元用自己的 Project（agent-q-<sessionID>-<ip>）落审计库，
// 不清理会随扫描量无界增长撑爆节点磁盘。
//
// 但**不能按"会话是否在途"当唯一依据**：队列任务一收敛，刚写进去的证据就被判陈旧删除，
// 节点「数据库管理」永远是空的（实测任务结束 20 秒后 6 条结果被清空）。审计库是事后
// 排障用的，必须留一段时间，只在超期或超容量时才回收。
func auditJanitor() {
	if !scanner.AuditEnabled() {
		return
	}
	tk := time.NewTicker(5 * time.Minute)
	defer tk.Stop()
	for {
		select {
		case <-tk.C:
		}
		pruneStaleAuditProjects()
	}
}

// auditRetain 审计数据保留期（默认 7 天，AUDIT_RETAIN_DAYS 可调）。
func auditRetain() time.Duration {
	days := 7
	if v := strings.TrimSpace(os.Getenv("AUDIT_RETAIN_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	return time.Duration(days) * 24 * time.Hour
}

// auditMaxBytes 审计库容量上限（默认 512MB，AUDIT_MAX_MB 可调）。
func auditMaxBytes() int64 {
	mb := 512
	if v := strings.TrimSpace(os.Getenv("AUDIT_MAX_MB")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			mb = n
		}
	}
	return int64(mb) << 20
}

// pruneStaleAuditProjects 按保留策略清理一次；返回被清掉的 Project（便于日志/排查）。
func pruneStaleAuditProjects() []string {
	keep := liveQueueSessions()
	removed, kept := scanner.PruneAuditByPolicy(scanner.EngineDBPath(), keep, auditRetain(), auditMaxBytes())
	if len(removed) > 0 {
		log.Printf("[审计库] 清理超期/超量的会话 %d 个（在途 %d 个保留，其余保留 %d 天）",
			len(removed), len(keep), int(auditRetain().Hours()/24))
	}
	_ = kept
	return removed
}

// liveQueueSessions 本节点当前仍可消费的队列会话集合（拿不到服务端列表时保守返回 nil：
// 保守 = 一个都不删，宁可多留一轮也不误删在途任务的审计数据）。
func liveQueueSessions() map[uint]bool {
	resp, err := agentReq("GET", fmt.Sprintf("%s/api/agent/nodes/%d/queue-tasks", *serverURL, nodeID), nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var payload struct {
		Tasks []queueTaskRef `json:"tasks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil
	}
	keep := make(map[uint]bool, len(payload.Tasks))
	for _, t := range payload.Tasks {
		if t.SessionID > 0 {
			keep[t.SessionID] = true
		}
	}
	return keep
}

func kickQueue() {
	select {
	case queueWake <- struct{}{}:
	default:
	}
}

// consumeQueue 扫一遍可领任务；返回本轮实际消费（领取并执行）的单元数。
func consumeQueue() int {
	resp, err := agentReq("GET", fmt.Sprintf("%s/api/agent/nodes/%d/queue-tasks", *serverURL, nodeID), nil)
	if err != nil {
		return 0
	}
	var payload struct {
		Tasks []queueTaskRef `json:"tasks"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()

	K := queueUnitConcurrency()
	consumed := 0
	for _, t := range payload.Tasks {
		if !t.Claimable {
			continue
		}
		// 目标并发单元数。注意 K 与 limit 是**两个不同的闸**：
		//   limit = 同时在途的探针数（真正决定流量）
		//   K     = 同时跑几个 IP 单元
		// 总在途 ≈ min(K × 单元端口数, limit)。所以当单元端口数小（top100）时，
		// K 才是瓶颈：K=6×100=600 在途，limit 给到 1400 也用不上，白白浪费一半。
		// 这里按"想要的在途数 ÷ 单元端口数"反推 K，上限 32（服务端批量领取上限）。
		target := K
		done := make(chan struct{}, 64)
		inflight := 0
		atomic.StoreInt64(&statUnitsDone, 0)
		atomic.StoreInt64(&statUnitsOpen, 0)
		atomic.StoreInt64(&statWebFound, 0)
		lastStat := time.Now()
		// stopped 会被 K 个 worker 并发写、主循环并发读：必须是原子的。
		// （早前是裸 bool，go test -race 下是 data race；语义上是"服务端取消该任务 →
		//  不再补位，等在途跑完即退"。）
		var stopped atomic.Bool
		for {
			// 已取消：绝不再领新单元，只等在途收工。
			// （旧写法只在 inflight==0 时退出，等于"取消后还按空位继续领"——
			//  实测表现为取消后又有单元被领走、扫完上报失败，产生 failed_unit。）
			if stopped.Load() {
				if inflight == 0 {
					break
				}
				<-done
				inflight--
				continue
			}
			// 终端里"人要看"的一行：扫了多少、其中多少有开放端口、多少是 Web 服务。
			// 每 5s 一行，取代原来"每个单元两行"（1112 个单元就是 2000 行噪音）。
			if time.Since(lastStat) >= 5*time.Second {
				lastStat = time.Now()
				log.Printf("[队列] 任务 #%d 进行中：已扫 %d 台，其中 %d 台有开放端口、%d 台有 Web 服务，在途单元 %d",
					t.TaskID, atomic.LoadInt64(&statUnitsDone), atomic.LoadInt64(&statUnitsOpen),
					atomic.LoadInt64(&statWebFound), inflight)
			}
			want := target - inflight
			if want <= 0 {
				<-done // 等任一单元收工再补位
				inflight--
				continue
			}
			c, err := claimUnits(t.TaskID, want)
			if err == nil && c == nil {
				// 服务端 200 + 空 body 时上游会返回 (nil,nil)；后面要读 c.Cmd，
				// 不兜住就是 nil pointer panic（node 挂掉，等 watchdog 拉起）。
				log.Printf("[队列] 任务 #%d 领取响应为空，本轮跳过", t.TaskID)
				break
			}
			if err != nil {
				log.Printf("[队列] 任务 #%d 领取失败: %v", t.TaskID, err)
				if inflight > 0 { // 别空转打服务端：没活就等在途收工
					<-done
					inflight--
					continue
				}
				break
			}
			// 任务级持久投影：把任务当前 pause/limit 状态应用到该任务共享 limiter。
			// 键是 taskID（K 路单元共用一个 ctrl），带 seq 乱序防护；幂等，可每轮调用。
			applyQueueCtrl(t.TaskID, c.Cmd)
			// batch 必须是本轮 claim 的**快照**：c 会在下一轮 claimUnits 被重新赋值，
			// 而下面 URL 起的 goroutine 是异步执行的 —— 直接捕 c 会让先起的单元读到
			// 后一轮响应（task 配置 / nodeConf / sessionID 兜底全可能对不上）。
			batch := c
			units := batch.unitList()
			// 用本批单元的端口数反推该跑几个单元：想跑满在途，就得让 K 足够大。
			// 全端口扫描（65535/单元）时会算出 K=1，正好避免 2M 个探针 goroutine。
			if len(units) > 0 && units[0].ProbesTotal > 0 {
				if n := autoUnitConcurrency(units[0].ProbesTotal); n > 0 {
					target = n
				}
			}
			if len(units) == 0 {
				if c != nil && c.Paused {
					log.Printf("[队列] 任务 #%d 已暂停，停领新单元（在途单元跑完即止）", t.TaskID)
				}
				if inflight > 0 {
					<-done
					inflight--
					continue
				}
				break
			}
			for i := range units {
				u := units[i]
				inflight++
				go func(u claimUnitRef) {
					defer func() {
						if r := recover(); r != nil {
							log.Printf("[队列] 单元 %s 执行异常: %v", u.IP, r)
						}
						done <- struct{}{}
					}()
					if runQueueUnit(t.TaskID, batch, u) {
						stopped.Store(true) // 取消：多 worker 下幂等——在途跑完就不再补位
					}
				}(u)
			}
			consumed += len(units)
		}
		for inflight > 0 { // 收尾：等在途全部落盘
			<-done
			inflight--
		}
		if stopped.Load() {
			log.Printf("[队列] 任务 #%d 已被取消，退出领取循环", t.TaskID)
		}
		// 任务收敛（完成/取消/本轮领空）→ 释放任务级共享 limiter，避免句柄泄漏。
		// 若任务之后又被领取，EnsureTaskCtrl 会用节点默认并发重建，pause/limit 由
		// claim 响应里的 cmd 重新投影（幂等，不会丢）。
		scanner.UnregisterTaskCtrl(t.TaskID)
	}
	return consumed
}

// claimUnits 一次批量领取最多 n 个单元（服务端一条 SQL 领完，SKIP LOCKED 原子）。
// n=1 时与旧的单领行为等价；老服务端不认 n 也没关系——它会回 1 个（unit 字段兜底）。
func claimUnits(taskID uint, n int) (*claimResp, error) {
	if n <= 0 {
		n = 1
	}
	body, _ := json.Marshal(map[string]interface{}{"nodeId": nodeID, "n": n})
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/agent/tasks/%d/claim", *serverURL, taskID), body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		log.Printf("[队列] claim 任务 #%d 被拒 HTTP %d: %s", taskID, resp.StatusCode, string(b))
		return nil, nil
	}
	var c claimResp
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// runQueueUnit 执行一个单 IP 单元（与 runAgentTask 同构：取消重试 StopScan、
// cmd 幂等投影、进度/结果流式上报；差别只在目标=1 个 IP 且心跳带 ip 续租）。
//
// 返回值 stopTask=true 表示服务端已取消该任务（停止/删除），调用方应立刻退出
// 该任务的领取循环，不要再 claim 下一个单元。
func runQueueUnit(taskID uint, c *claimResp, u claimUnitRef) (stopTask bool) {
	at := u.SessionID
	if at == 0 {
		at = c.Unit.SessionID
	}
	task := c.Task
	conf := c.NodeConf
	thread := conf.Concurrency
	if thread <= 0 {
		thread = 1000
	}
	// 超时**只由任务设定**：节点侧不再有超时配置（同一批节点跑同一个任务，
	// 超时必须是任务属性，否则两台机器对同一目标给出不同结论）。
	// 任务里的单位就是毫秒；<100 的老数据按秒兜底换算，没填兜底 1500ms。
	timeout := timeoutMsOf(task.Timeout)
	ports := task.Ports
	switch task.PortMode {
	case "top100":
		ports = ""
	case "all":
		ports = "1-65535"
	}
	// ProjectID 单元级唯一：同会话串行执行不会重叠，但取消句柄按单元精确命中
	proj := fmt.Sprintf("agent-q-%d-%s", at, u.IP)
	opts := scanner.ScanOptions{
		ProjectID: proj,
		Modules:   task.Modules, Finger: task.Finger, Ports: ports,
		Thread: thread, Timeout: timeout, NoPing: task.NoPing, NoSmart: task.NoSmart,
		ExtraArgs: task.ExtraArgs,
		// K 路单元共享同一份任务级许可池：并发总量由它统一约束，
		// "/control limit" 与 pause 一次对所有在途单元生效（键=taskID，不会被后启动单元覆盖）。
		// 并发先按本机 nofile 钳一次，避免把机器推到 fd 墙（那会产出假阴性）。
		Ctrl: queueLimiter(taskID, thread, timeout),
		// 本节点链路自检发现的"被代答端口"（如 Docker Desktop 代理接管 80/443）
		InterceptedPorts: linkIntercepted,
	}
	// 逐单元的"领取成功"不再打印：1112 个单元就是 1112 行，人眼看不到任何信息。
	// 需要跟踪单个单元时看"进行中/开放端口"那两行就够，排查再开日志级别。

	// 取消通道：心跳响应 cancelled=true → StopScan 重试直至命中句柄（预算 <5s）
	scanReturned := make(chan struct{})
	var closeOnce sync.Once
	closeReturned := func() { closeOnce.Do(func() { close(scanReturned) }) }
	defer closeReturned()
	doCancel := func() {
		go func() {
			for i := 0; i < 40; i++ {
				if scanner.StopScan(proj) {
					return
				}
				select {
				case <-scanReturned:
					return
				case <-time.After(150 * time.Millisecond):
				}
			}
		}()
	}

	var mu sync.Mutex
	scanned, total := 0, int(u.ProbesTotal)
	ppsVal := 0.0
	openFound, identified := 0, 0
	// doneLine 引擎的完成行原文（`[扫描] 完成 65535/65535 探针，耗时 …，开放 6 个…`）。
	// 单独跑二进制时这行直接打在终端；平台上它属于 progress 行（会刷屏所以不逐行打），
	// 但**每个单元就一行**，值得留到最后和命中明细一起打出来 —— 这样两个入口的
	// 「完成」措辞完全一致，对着看不用翻译。
	doneLine := ""
	lastPct := -1
	finished := false
	cancelled := false

	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		appliedPaused := false
		lastCtrlSeq := int64(-1) // 已记录日志的调控版本号（避免 K 路重复打日志）
		n := 0
		for range tk.C {
			mu.Lock()
			done := finished
			s, t2, lp := scanned, total, lastPct
			pp, of, idf := ppsVal, openFound, identified
			mu.Unlock()
			if done {
				return
			}
			pct := 0
			if lp >= 0 {
				pct = lp
			} else if t2 > 0 {
				pct = s * 100 / t2
			}
			if pct > 100 {
				pct = 100
			}
			n++
			r := reportUnitProgress(at, taskID, u.IP, s, t2, pp, of, idf, pct, n%2 == 1)
			if r.Cancelled {
				log.Printf("[队列] 会话 #%d 收到取消：停掉单元 %s 的扫描并退出领取循环", at, u.IP)
				mu.Lock()
				cancelled = true
				finished = true
				mu.Unlock()
				doCancel()
				return
			}
			cc := r.Cmd
			action := cc.Action
			if cc.Paused {
				action = "pause"
			}
			// 键=taskID：K 路共用同一个 ctrl，任一单元的心跳都能冻结/调速全部在途单元。
			// seq 单调：晚到的老心跳（seq 更小）被丢弃，不会把新速率盖回旧值。
			if scanner.ApplyTaskCtrl(taskID, scanner.ScanCtl{
				Action: action, Concurrency: cc.Concurrency, TimeoutMs: cc.TimeoutMs}, cc.Seq) {
				switch action {
				case "pause":
					if !appliedPaused {
						log.Printf("[队列] 会话 #%d 调控：全部在途单元已暂停（task#%d seq=%d）", at, taskID, cc.Seq)
						appliedPaused = true
					}
				case "limit":
					if cc.Seq != lastCtrlSeq {
						log.Printf("[队列] 会话 #%d 调控：限速 limit=%d 超时=%dms seq=%d（下一探针生效）",
							at, cc.Concurrency, cc.TimeoutMs, cc.Seq)
						lastCtrlSeq = cc.Seq
					}
					appliedPaused = false
				default:
					if appliedPaused {
						log.Printf("[队列] 会话 #%d 调控：扫描已恢复 seq=%d", at, cc.Seq)
						appliedPaused = false
					}
				}
			}
		}
	}()

	// 硬超时兜底。暂停（pause）在引擎里是"冻结在途探针"而不是取消 ctx —— 这是刻意的，
	// 为了恢复后能原地接着跑。代价是：如果控制链路失联（服务端挂了/节点被摘掉），
	// 没人再发 resume，这个单元就会永远挂在 limiter 上，goroutine 与 socket 都回不来。
	// 所以给一个与暂停状态无关的绝对上限：理论最坏耗时 = 探针数 × 超时 ÷ 最小在途。
	hard := unitHardTimeout(u.ProbesTotal, timeout)
	hardTimer := time.AfterFunc(hard, func() {
		log.Printf("[队列] 单元 %s 超过硬上限 %s，强制中止（可能是暂停后控制链路失联）", u.IP, hard)
		scanner.StopScan(opts.ProjectID)
	})
	defer hardTimer.Stop()

	results, err := scanner.RunPortScan([]string{u.IP}, fetchExcludes(), opts,
		func(line string, isProgress bool) {
			if isProgress {
				if a, b, ok := progPair(line); ok && b > 0 {
					mu.Lock()
					if b > total {
						total = b
					}
					if a > scanned && a <= total {
						scanned = a
					}
					mu.Unlock()
				}
				if v, ok := ppsOf(line); ok {
					mu.Lock()
					ppsVal = v
					mu.Unlock()
				}
				if a, b, ok := openPair(line); ok {
					mu.Lock()
					if a > openFound {
						openFound = a
					}
					if b > identified {
						identified = b
					}
					mu.Unlock()
				}
				if v, ok := pctOf(line); ok {
					mu.Lock()
					if v > lastPct {
						lastPct = v
					}
					mu.Unlock()
				}
			}
			// 完成行只留不给终端（下面在单元收尾时连同命中明细一起打）
			if isProgress {
				if strings.Contains(line, "[扫描] 完成") {
					mu.Lock()
					doneLine = line
					mu.Unlock()
				}
				// 其余进度行不打：它有 2s 一次的节奏、而且是"每单元一份"，
				// 7 个单元就 7 行/2s，1112 个单元能把终端刷爆。真正的进度看
				// 「[队列] 任务 #N 进行中：已扫 X 台…」那一行（5s 一次，全局口径）。
				return
			}
			// 只过滤「落库路径」这一行（每单元都打，且只是路径）。
			// 「扫描参数」不能过滤：它是进程级 once（engineParamOnce），只出现一次，
			// 而且承载着"启发式开没开、优先哪些端口"这类现场信息。
			// 之前用 strings.Contains(line, "[审计库]") 一把过滤，把建表失败也吞了，
			// "数据库管理为什么是空的"因此无从查起。
			if strings.Contains(line, "[审计库] 落库路径") {
				return
			}
			// 带 [任务 #会话] 前缀：服务端 updateShardLog 按该标记切分会话日志
			log.Printf("[任务 #%d] [引擎] %s", at, line)
		},
		func(batch []scanner.ScanResult) {
			for i := 0; i < len(batch); i += 200 {
				end := i + 200
				if end > len(batch) {
					end = len(batch)
				}
				postResults(taskID, batch[i:end])
			}
		})

	mu.Lock()
	fd, ft, of, idf, pp := scanned, total, openFound, identified, ppsVal
	if len(results) > of {
		of = len(results)
		idf = of
	}
	wasCancelled := cancelled
	finished = true
	mu.Unlock()
	wg.Wait()

	// 反馈给智能调速：这一单元实际扫了多少探针（用于判断窗口内是否真在干活）
	if autoPilot != nil && !wasCancelled {
		autoPilot.note(int(fd))
	}

	switch {
	case wasCancelled:
		// 取消：单元由服务端 StopTask 已回 pending；结果已随流 flush，这里只停不报。
		log.Printf("[队列] 单元 %s 已取消（部分结果 %d 条已流式上报）", u.IP, len(results))
	case err != nil:
		if errors.Is(err, portscan.ErrLocalResourceExhausted) {
			// 本机 fd/端口不够，这一轮的结果不可信：绝不能落 done（否则就是静默假阴性）
			log.Printf("[队列] 错误：本地句柄/资源不足，单元 %s 结果不可信，已退回队列（请调大 nofile 或调小并发）：%v", u.IP, err)
		} else {
			log.Printf("[队列] 单元 %s 失败: %v（回池重试）", u.IP, err)
		}
		// 带 failed 终报让 reaper 逻辑即时回池（不等租约过期；迟到心跳命中不到 leased 会静默忽略）
		reportUnitFinal(at, taskID, u.IP, fd, ft, of, idf, pp, "failed")
	default:
		if fd == 0 {
			fd = ft // 快单元没赶上进度行：按满额计
		}
		reportUnitFinal(at, taskID, u.IP, fd, ft, of, idf, pp, "done")
		// 只打"真扫到东西"的单元。1112 个单元里九成是"开放 0 个"，全打出来
		// 就是 2000 行噪音，人眼反而看不到关键信息：哪台活着、上面跑的是什么。
		if len(results) > 0 {
			atomic.AddInt64(&statUnitsOpen, 1)
			mu.Lock()
			dl := doneLine
			mu.Unlock()
			tail := fmt.Sprintf("%s 开放 %d 个%s", u.IP, len(results), openPortsBrief(results))
			if w := webBrief(results); w != "" {
				atomic.AddInt64(&statWebFound, 1)
				tail += "｜Web：" + w
			}
			// 非 Web 的服务识别结果单独一段：以前全都塞在「Web：」里，
			// 于是 OpenSSH / rpcbind / Oracle TNS 都被当成 Web 服务显示，
			// 看日志的人第一眼就会怀疑识别是不是坏了。
			if sv := svcBrief(results); sv != "" {
				tail += "｜服务：" + sv
			}
			if dl != "" {
				// 与 CLI 完全同一个前缀与措辞，后面接本 IP 的命中明细
				log.Printf("%s｜%s", dl, tail)
			} else {
				log.Printf("[扫描] 完成 %s", tail)
			}
		}
		atomic.AddInt64(&statUnitsDone, 1)
	}
	return wasCancelled
}

// openPortsBrief 把本单元开放的端口压成一行（最多 12 个，超出用 … 收尾）。
// 例：`（22,80,135,139,445）`，用于终端里一眼看出这台机器上有什么。
func openPortsBrief(results []scanner.ScanResult) string {
	if len(results) == 0 {
		return ""
	}
	ports := make([]int, 0, len(results))
	for _, r := range results {
		ports = append(ports, r.Port)
	}
	sort.Ints(ports)
	const maxShow = 12
	var b strings.Builder
	b.WriteString("（")
	for i, p := range ports {
		if i >= maxShow {
			b.WriteString("…")
			break
		}
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(strconv.Itoa(p))
	}
	b.WriteString("）")
	return b.String()
}

// webBrief 把本单元识别到的 Web 服务压成一行（最多 4 个）：
// `198.19.0.106:80 nginx/1.20（200 登录页）`
// 终端里最该看清的两件事就是"哪台活着""上面跑什么"，其余都是过程噪音。
//
// 只收 HTTP/HTTPS：这条线叫「Web：」，就得真的只有 Web。
// 早期把"有指纹就算"也算进来，OpenSSH、rpcbind、Oracle TNS 全挂到 Web 后面，
// 一眼就让人以为识别结果串了。
func webBrief(results []scanner.ScanResult) string {
	var parts []string
	for _, r := range results {
		if !isWebResult(r) {
			continue
		}
		item := fmt.Sprintf("%s:%d", r.IP, r.Port)
		if r.Mid != "" {
			item += " " + r.Mid
		} else if r.Service != "" {
			item += " " + r.Service
		}
		if r.StatusCode != "" {
			item += " " + r.StatusCode
		}
		if r.Title != "" {
			item += "（" + truncRunes(r.Title, 24) + "）"
		}
		parts = append(parts, item)
		if len(parts) >= 4 {
			parts = append(parts, "…")
			break
		}
	}
	return strings.Join(parts, "；")
}

// svcBrief 把非 Web 的识别结果压成一行（最多 4 个）：
// `198.18.48.234:445 Microsoft SMB；198.18.48.237:27017 MongoDB`
// 只收"拿到了产品指纹"的端口，裸 TCP（只有端口开着、没识别出来）不占版面。
func svcBrief(results []scanner.ScanResult) string {
	var parts []string
	for _, r := range results {
		if isWebResult(r) {
			continue
		}
		name := r.Mid
		if name == "" {
			name = r.Fingerprint
		}
		if name == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%d %s", r.IP, r.Port, truncRunes(name, 24)))
		if len(parts) >= 4 {
			parts = append(parts, "…")
			break
		}
	}
	return strings.Join(parts, "；")
}

// isWebResult 判定一条结果是否是 Web 服务（协议或状态码任一命中）。
func isWebResult(r scanner.ScanResult) bool {
	if strings.EqualFold(r.Protocol, "HTTP") || strings.EqualFold(r.Protocol, "HTTPS") ||
		strings.EqualFold(r.Service, "http") || strings.EqualFold(r.Service, "https") {
		return true
	}
	return r.StatusCode != "" && (r.Fingerprint != "" || r.Title != "")
}

// truncRunes 按字符截断（中文标题不能按字节切）。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// unitHardTimeout 单个单元的绝对耗时上限。
//
//	下限 10 分钟：正常单元（100 端口 × 1.5s ÷ 数百在途）只要几秒，10 分钟足够容错；
//	上限 2 小时：全端口扫描（65535 端口）单 IP 也要跑很久，不能一刀切。
//	估算口径：探针数 × 单探针超时 ÷ 最小在途(100)，再乘 3 留余量。
func unitHardTimeout(probes int64, timeoutMs int) time.Duration {
	const minInflight = 100
	if probes <= 0 {
		return 10 * time.Minute
	}
	if timeoutMs <= 0 {
		timeoutMs = 1500
	}
	est := time.Duration(probes) * time.Duration(timeoutMs) * time.Millisecond / minInflight * 3
	if est < 10*time.Minute {
		est = 10 * time.Minute
	}
	if est > 2*time.Hour {
		est = 2 * time.Hour
	}
	return est
}

// reportUnitProgress 队列心跳（带 ip）：续租 + 单元读数；返回取消/调控指令。
func reportUnitProgress(sessionID, taskID uint, ip string, scanned, total int, pps float64, open, identified, pct int, withLog bool) progressResp {
	payload := map[string]interface{}{
		"ip": ip, "probesDone": scanned, "probesTotal": total, "pps": pps,
		"openFound": open, "identified": identified,
		"total": total, "scanned": scanned, "progress": pct, "message": "扫描中",
	}
	if withLog {
		payload["log"] = logRing.Snapshot()
	}
	body, _ := json.Marshal(payload)
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/agent/tasks/%d/progress", *serverURL, sessionID), body)
	if err != nil {
		return progressResp{}
	}
	defer resp.Body.Close()
	var r progressResp
	_ = json.NewDecoder(resp.Body).Decode(&r)
	return r
}

// reportUnitFinal 单元终报（done/failed）。
func reportUnitFinal(sessionID, taskID uint, ip string, done, total int, open, identified int, pps float64, status string) {
	payload := map[string]interface{}{
		"ip": ip, "probesDone": done, "probesTotal": total, "pps": pps,
		"openFound": open, "identified": identified,
		"unitDone": status == "done", "unitStatus": status,
		"total": total, "scanned": done, "progress": 100, "message": "单元" + status,
	}
	body, _ := json.Marshal(payload)
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/agent/tasks/%d/progress", *serverURL, sessionID), body)
	if err == nil {
		resp.Body.Close()
	}
}

// countPortsIn 估算端口数量：空=Top100；支持 "1-65535"、"80,443"、"1-1024,3389"
func countPortsIn(ports string) int {
	ports = strings.TrimSpace(ports)
	if ports == "" {
		return 100 // 默认 Top100
	}
	n := 0
	for _, seg := range strings.Split(ports, ",") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if i := strings.Index(seg, "-"); i > 0 {
			a, e1 := strconv.Atoi(strings.TrimSpace(seg[:i]))
			b, e2 := strconv.Atoi(strings.TrimSpace(seg[i+1:]))
			if e1 == nil && e2 == nil && a > 0 && b >= a {
				n += b - a + 1
			}
		} else if _, err := strconv.Atoi(seg); err == nil {
			n++
		}
	}
	if n == 0 {
		return 100
	}
	return n
}

func localIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "unknown"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

func registerOnce(tk string) error {
	body, _ := json.Marshal(map[string]string{"name": *nodeName, "ip": localIP(), "token": tk, "version": myVersion})
	resp, err := http.Post(*serverURL+"/api/nodes/register", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(data))
	}
	var node struct {
		ID    uint   `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &node); err != nil {
		return fmt.Errorf("解析注册响应失败: %s", string(data))
	}
	if node.ID == 0 {
		return fmt.Errorf("响应中缺少节点 ID: %s", string(data))
	}
	nodeID = node.ID
	if node.Token != "" {
		saveNodeToken(node.ID, node.Token)
	}
	return nil
}

func register() error {
	// 已在本机保存过节点 ID + 长期令牌：直接复用，跳过注册
	// （加入令牌是一次性的，重启后不能再用）
	if nodeID > 0 && nodeToken != "" {
		return nil
	}
	err := registerOnce(*token)
	// 兜底：加入令牌是 server 内存态（5 分钟、一次性），server 重启即全部失效。
	// 12-08 事故实测：节点 25 陷入 401 死循环两天。内网节点（私网来源 +
	// 服务端未禁 default-token）允许用 default-token 兜底注册，服务端有双重校验。
	if err != nil && strings.Contains(err.Error(), "HTTP 401") && *token != "default-token" {
		log.Printf("[节点] 加入令牌被拒（服务端可能已重启导致内存令牌失效），尝试 default-token 兜底注册（仅限内网）")
		if err2 := registerOnce("default-token"); err2 == nil {
			return nil
		}
	}
	return err
}

func heartbeatLoop() {
	ticker := time.NewTicker(30 * time.Second)
	for range ticker.C {
		doHeartbeat()
	}
}

// doHeartbeat 心跳上报版本，并按服务端指令自更新/卸载。
// 心跳还带上审计库的 project 列表（节点「数据库管理」用）。
func doHeartbeat() {
	var projects []string
	if list, err := scanner.ListProjects(scanner.EngineDBPath()); err == nil {
		projects = list
	}
	if projects == nil {
		projects = []string{}
	}
	body, _ := json.Marshal(map[string]interface{}{"version": myVersion, "arch": runtime.GOARCH, "projects": projects})
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/nodes/%d/heartbeat", *serverURL, nodeID), body)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	// 节点在中心已被删除时，本地凭据即失效：
	// 清掉凭据并退出，由 systemd / 计划任务带着 -token 重启完成重新注册。
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound {
		log.Printf("[节点] 凭据已失效（HTTP %d），节点可能已在中心被删除，正在清除本地凭据并重新注册", resp.StatusCode)
		_ = os.Remove(agentStateFile)
		_ = os.Remove(legacyTokenFile)
		os.Exit(2)
	}
	var r struct {
		Upgrade       bool   `json:"upgrade"`
		Uninstall     bool   `json:"uninstall"`
		LatestVersion string `json:"latestVersion"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	// UpgradeReq=true 就强制重新下载（即使版本号相同，也允许用户手动重刷控制文件）
	if r.Upgrade && r.LatestVersion != "" {
		log.Printf("[节点] 收到升级指令 -> %s（当前 %s）", r.LatestVersion, myVersion)
		selfUpgrade(r.LatestVersion)
	}
	// Uninstall=true → 清理并退出
	if r.Uninstall {
		log.Printf("[节点] 收到卸载指令，开始清理...")
		selfUninstall()
	}
}

// selfUninstall 自清理：停止进程 + 删除服务/计划任务 + 删除文件
func selfUninstall() {
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)

	if runtime.GOOS == "windows" {
		// 写清理脚本到临时目录（不被安装目录删除影响）
		cleanup := os.Getenv("TEMP") + `\weijian-cleanup.ps1`
		script := fmt.Sprintf(`# 自清理脚本（由 scope-agent 生成）
Start-Sleep -Seconds 2
$Dir = "%s"
# 关键：先把当前目录切到 TEMP。否则进程的 CWD 就在安装目录里，
# Remove-Item 会因为"目录正在使用"而静默失败（实测残留 scope-agent.exe）。
Set-Location -Path $env:TEMP
taskkill /F /IM scope-agent.exe 2>$null
schtasks /Delete /TN "WeijianAgent" /F 2>$null
schtasks /Delete /TN "WeijianAgentWatchdog" /F 2>$null
# 只删 agent 自己的文件，用户文件保留
foreach ($f in @("scope-agent.exe", "start-agent.bat", "agent.json", "agent.token")) {
    Remove-Item -Force -LiteralPath (Join-Path $Dir $f) -ErrorAction SilentlyContinue
}
# 目录空了才删；非空说明还有用户的文件，保留目录
if ((Get-ChildItem -LiteralPath $Dir -Force -ErrorAction SilentlyContinue | Measure-Object).Count -eq 0) {
    Remove-Item -Force -LiteralPath $Dir -ErrorAction SilentlyContinue
}
Remove-Item -Force -LiteralPath $PSCommandPath -ErrorAction SilentlyContinue
`, dir)
		os.WriteFile(cleanup, []byte(script), 0644)

		// 启动清理脚本（后台）；CWD 设在 TEMP，避免占用安装目录
		cmd := exec.Command("powershell.exe", "-WindowStyle", "Hidden", "-NoProfile",
			"-ExecutionPolicy", "Bypass", "-File", cleanup)
		cmd.Dir = os.Getenv("TEMP")
		cmd.Start()
		log.Printf("[节点] 清理脚本已启动（Windows），退出")
	} else {
		// Linux/Mac：写清理脚本到 /tmp
		cleanup := "/tmp/weijian-cleanup.sh"
		script := fmt.Sprintf(`#!/bin/bash
# 自清理脚本（由 scope-agent 生成）
DIR="%s"
cd / || cd /tmp
sleep 2
systemctl stop weijian-agent 2>/dev/null
systemctl disable weijian-agent 2>/dev/null
rm -f /etc/systemd/system/weijian-agent.service
systemctl daemon-reload 2>/dev/null
rm -f "$DIR/scope-agent" "$DIR/start-agent.sh" "$DIR/agent.json" "$DIR/agent.token"
rmdir "$DIR" 2>/dev/null
rm -f /tmp/weijian-cleanup.sh
`, dir)
		os.WriteFile(cleanup, []byte(script), 0755)

		// 启动清理脚本（后台）；CWD 切到 /，否则删不掉 agent 所在的目录
		cmd := exec.Command("bash", cleanup)
		cmd.Dir = "/"
		cmd.Start()
		log.Printf("[节点] 清理脚本已启动（Linux），退出")
	}
	os.Exit(0)
}

// streamLoop SSE 长连接：服务端有任务时唤醒，避免空轮询
func streamLoop() {
	for {
		url := fmt.Sprintf("%s/api/agent/stream/%d", *serverURL, nodeID)
		resp, err := agentReq("GET", url, nil)
		if err != nil {
			time.Sleep(5 * time.Second)
			continue
		}
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: wake") {
				log.Printf("[节点] 收到唤醒信号，拉取任务")
				go fetchAndRun()
				go kickQueue() // 队列模式：同样踢醒领取循环
			}
		}
		resp.Body.Close()
		time.Sleep(3 * time.Second) // 断线重连
	}
}

// fetchAndRun 拉取分配给本节点的待执行子任务
func fetchAndRun() {
	url := fmt.Sprintf("%s/api/agent/nodes/%d/tasks", *serverURL, nodeID)
	resp, err := agentReq("GET", url, nil)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var list []AgentTask
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return
	}
	for _, at := range list {
		if _, loaded := running.LoadOrStore(at.ID, &shardRun{}); loaded {
			continue // 已在执行
		}
		go runAgentTask(at)
	}
}

// runAgentTask 执行子任务。
//
// 控制面（v0.0.27）：
//   - 取消：每次心跳响应带 cancelled=true → taskCtx cancel → 引擎立即收敛，
//     已拿到的部分结果照常 flush 上报后 reportFinish；
//   - cmd 字段为调控通道骨架（当前恒为 none；运行期调速/暂停已按评审移除）。
func runAgentTask(at AgentTask) {
	defer running.Delete(at.ID)

	// 清理指令：删除审计库的指定 project
	if strings.HasPrefix(at.Message, "cleanup:") {
		var projects []string
		_ = json.Unmarshal([]byte(strings.TrimPrefix(at.Message, "cleanup:")), &projects)
		if len(projects) > 0 {
			dbPath := scanner.EngineDBPath()
			if err := scanner.DeleteProjects(dbPath, projects); err == nil {
				log.Printf("[任务 #%d] 已清理 %d 个 project: %v", at.ID, len(projects), projects)
			} else {
				log.Printf("[任务 #%d] 清理失败: %v", at.ID, err)
			}
		}
		reportFinish(at.ID, true)
		return
	}

	log.Printf("[任务 #%d] 开始：%s", at.ID, at.IPRanges)

	// 拉取任务配置 + 节点参数
	var detail taskDetail
	dResp, err := agentReq("GET", fmt.Sprintf("%s/api/agent/tasks/%d", *serverURL, at.ID), nil)
	if err != nil {
		log.Printf("[任务 #%d] 拉详情失败: %v", at.ID, err)
		reportFinish(at.ID, false)
		return
	}
	_ = json.NewDecoder(dResp.Body).Decode(&detail)
	dResp.Body.Close()

	task := detail.Task
	conf := detail.NodeConf
	thread := conf.Concurrency
	if thread <= 0 {
		thread = 1000
	}
	// 同上：超时只由任务设定（单位毫秒），没填兜底 1500ms
	timeout := timeoutMsOf(task.Timeout)

	targets := parseTargets(at.IPRanges)
	ports := task.Ports
	switch task.PortMode {
	case "top100":
		ports = ""
	case "all":
		ports = "1-65535"
	}

	opts := scanner.ScanOptions{
		ProjectID: fmt.Sprintf("agent-%d", at.ID),
		Modules:   task.Modules, Finger: task.Finger, Ports: ports,
		Thread: thread, Timeout: timeout, NoPing: task.NoPing, NoSmart: task.NoSmart,
		ExtraArgs:        task.ExtraArgs,
		InterceptedPorts: linkIntercepted,
	}

	// 取消 = 唯一入口 scanner.StopScan(opts.ProjectID)（评审拍板，不给 RunPortScan 塞 ctx）。
	// 引擎句柄在 RunBuiltinPortScan 入口即注册；心跳早于注册时靠重试兜底，
	// 平台取消→agent 生效预算 <5s（重试每 200ms；扫描返回后重试自动停止）。
	scanReturned := make(chan struct{})
	var closeOnce sync.Once
	closeReturned := func() { closeOnce.Do(func() { close(scanReturned) }) }
	defer closeReturned()
	doCancel := func() {
		go func() {
			for i := 0; i < 60; i++ {
				if scanner.StopScan(opts.ProjectID) {
					return // 句柄命中，引擎正在收敛
				}
				select {
				case <-scanReturned:
					return // 扫描已结束（可能压根没注册过句柄），无需再停
				case <-time.After(200 * time.Millisecond):
				}
			}
		}()
	}
	h := &shardRun{cancel: doCancel}
	if v, ok := running.Load(at.ID); ok {
		v.(*shardRun).cancel = doCancel
		h = v.(*shardRun)
	} else {
		running.Store(at.ID, h)
	}

	var mu sync.Mutex
	// total 的初始值＝IP 数 × 端口数（端口维度，与平台分母口径一致）。
	scanned, total := 0, len(targets)*countPortsIn(opts.Ports)
	lastPct := -1
	etaSec := 0
	finished := false
	cancelledByServer := false
	reportCount := 0

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		appliedPaused := false // 本地已应用的暂停态（与服务端投影对齐，避免重复打日志）
		for range tk.C {
			mu.Lock()
			done := finished
			s, t, lp, eta := scanned, total, lastPct, etaSec
			mu.Unlock()
			if done {
				return
			}
			pct := 0
			if lp >= 0 {
				pct = lp
			} else if t > 0 {
				pct = s * 100 / t
			}
			if pct > 100 {
				pct = 100
			}
			reportCount++
			cmd := reportProgressWithLog(at.ID, t, s, pct, eta, "扫描中", reportCount%2 == 1)
			if cmd.Cancelled {
				log.Printf("[任务 #%d] 收到取消指令，终止扫描（保留部分结果）", at.ID)
				mu.Lock()
				cancelledByServer = true
				finished = true
				mu.Unlock()
				doCancel() // 唯一取消入口：重试 StopScan 直至命中引擎句柄
				return
			}
			// 应用调控指令（幂等状态投影 → ControlScan；句柄未注册时 false，下条心跳再试）
			c := cmd.Cmd
			switch {
			case c.Paused || c.Action == "pause":
				if scanner.ControlScan(opts.ProjectID, scanner.ScanCtl{Action: "pause"}) && !appliedPaused {
					log.Printf("[任务 #%d] 调控：扫描已暂停（许可清零，在途探针自然结束）", at.ID)
					appliedPaused = true
				}
			case c.Action == "limit":
				if scanner.ControlScan(opts.ProjectID, scanner.ScanCtl{
					Action: "limit", Concurrency: c.Concurrency, TimeoutMs: c.TimeoutMs}) && appliedPaused {
					log.Printf("[任务 #%d] 调控：限速 %d/%dms 并解除暂停", at.ID, c.Concurrency, c.TimeoutMs)
					appliedPaused = false
				}
			default: // none/resume：若本地处于暂停态，恢复
				if appliedPaused {
					if scanner.ControlScan(opts.ProjectID, scanner.ScanCtl{Action: "resume"}) {
						log.Printf("[任务 #%d] 调控：扫描已恢复", at.ID)
						appliedPaused = false
					}
				}
			}
		}
	}()

	// 流式扫描：onResult 每批（≤200 条）实时回传；引擎内部已按批回调，这里直接转发
	results, err := scanner.RunPortScan(targets, fetchExcludes(), opts, func(line string, isProgress bool) {
		if isProgress {
			// 进度行：「[自研引擎] 扫描中 45%（4500/10000 探针，已用 3s，剩余 6s）｜613 探针/秒｜开放端口 2 个，已识别 2 个」
			if a, b, ok := progPair(line); ok && b > 0 {
				mu.Lock()
				if b > total {
					total = b
				}
				if a > scanned && a <= total {
					scanned = a
				}
				mu.Unlock()
			}
			if v, ok := pctOf(line); ok {
				mu.Lock()
				if v > lastPct {
					lastPct = v
				}
				mu.Unlock()
			}
			if sec := etaOf(line); sec > 0 {
				mu.Lock()
				etaSec = sec
				mu.Unlock()
			}
		}
		log.Printf("[任务 #%d] %s", at.ID, line)
	}, func(batch []scanner.ScanResult) {
		// 实时回传（引擎聚合器已按 ≤200 条分批，这里再兜一层切片防超限）
		for i := 0; i < len(batch); i += 200 {
			end := i + 200
			if end > len(batch) {
				end = len(batch)
			}
			postResults(at.TaskID, batch[i:end])
		}
	})

	mu.Lock()
	finished = true
	wasCancelled := cancelledByServer
	mu.Unlock()
	wg.Wait()

	if err != nil {
		if wasCancelled || strings.Contains(err.Error(), "context canceled") {
			// 取消：**不报 finish、不改分片状态**（平台 StopTask 已把分片置 cancelled、
			// 主任务置 stopped，agent 只负责停扫描并收尾；补报会把 cancelled 判成 done）。
			// 部分结果照常上传：引擎回调里已 flush 的批次不重发（results 与回调同源）。
			log.Printf("[任务 #%d] 已取消，保留 %d 条部分结果（已随流式回调上报）", at.ID, len(results))
			return
		}
		log.Printf("[任务 #%d] 失败: %v", at.ID, err)
		reportFinish(at.ID, false)
		return
	}
	reportProgressPlain(at.ID, total, total, 100, "完成")
	reportFinish(at.ID, true)
	log.Printf("[任务 #%d] 完成，%d 条结果（实时流式已上报）", at.ID, len(results))
}

// progressResp 心跳响应：取消标记 + 调控指令（幂等状态）
type progressResp struct {
	Cancelled bool    `json:"cancelled"`
	Cmd       ctrlCmd `json:"cmd"`
}

// reportProgressWithLog 上报进度；withLog=true 时附带最近日志。返回服务端指令。
func reportProgressWithLog(id uint, total, scanned, pct, eta int, msg string, withLog bool) progressResp {
	payload := map[string]interface{}{
		"total": total, "scanned": scanned, "progress": pct, "eta": eta, "message": msg,
	}
	if withLog {
		payload["log"] = logRing.Snapshot()
	}
	body, _ := json.Marshal(payload)
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/agent/tasks/%d/progress", *serverURL, id), body)
	if err != nil {
		return progressResp{}
	}
	defer resp.Body.Close()
	var r progressResp
	_ = json.NewDecoder(resp.Body).Decode(&r)
	return r
}

// reportProgressPlain 简单进度上报（收尾用）
func reportProgressPlain(id uint, total, scanned, pct int, msg string) {
	body, _ := json.Marshal(map[string]interface{}{
		"total": total, "scanned": scanned, "progress": pct, "eta": 0, "message": msg,
	})
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/agent/tasks/%d/progress", *serverURL, id), body)
	if err == nil {
		resp.Body.Close()
	}
}

func reportFinish(id uint, ok bool) {
	// 带上最终日志，避免 terminal_log 停留在最后一次 withLog=true 的时刻（比如 16%）
	body, _ := json.Marshal(map[string]interface{}{"ok": ok, "log": logRing.Snapshot()})
	resp, err := agentReq("POST", fmt.Sprintf("%s/api/agent/tasks/%d/finish", *serverURL, id), body)
	if err == nil {
		resp.Body.Close()
	}
}

var resultClient = &http.Client{Timeout: 120 * time.Second}

func postResults(taskID uint, results []scanner.ScanResult) {
	if len(results) == 0 {
		return
	}
	body, _ := json.Marshal(map[string]interface{}{"taskId": taskID, "results": results})
	req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/nodes/%d/results", *serverURL, nodeID), bytes.NewReader(body))
	if err != nil {
		log.Printf("[节点] 结果上报请求构造失败: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if nodeToken != "" {
		req.Header.Set("X-Node-Token", nodeToken)
	}
	resp, err := resultClient.Do(req)
	if err != nil {
		log.Printf("[节点] 结果上报失败（%d 条）: %v", len(results), err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		log.Printf("[节点] 结果上报被拒绝（HTTP %d）: %s", resp.StatusCode, string(b))
	}
}

// 进度行解析统一走 scanner.ParseProgress（正则只有一份，见 internal/scanner/progline.go）。
// 这里只保留一个"同一行只解析一次"的缓存：logFn 里一行会被问 4~5 次。
var (
	progCacheMu   sync.Mutex
	progCacheLine string
	progCacheInfo scanner.ProgInfo
	progCacheOK   bool

	durRe = regexp.MustCompile(`(\d+)([hms])`)
)

func progParseOnce(line string) (scanner.ProgInfo, bool) {
	progCacheMu.Lock()
	defer progCacheMu.Unlock()
	if line != "" && line == progCacheLine {
		return progCacheInfo, progCacheOK
	}
	info, ok := scanner.ParseProgress(line)
	progCacheLine, progCacheInfo, progCacheOK = line, info, ok
	return info, ok
}

// parseDurationSec 把 10m54s / 1h2m3s / 45s 转成秒
func parseDurationSec(s string) int {
	total := 0
	for _, m := range durRe.FindAllStringSubmatch(s, -1) {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "h":
			total += n * 3600
		case "m":
			total += n * 60
		case "s":
			total += n
		}
	}
	return total
}

func parseTargets(input string) []string {
	fields := strings.FieldsFunc(input, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';' || r == ' '
	})
	var out []string
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// fetchExcludes 从中心拉取免扫描清单
func fetchExcludes() []string {
	resp, err := http.Get(*serverURL + "/api/excludes")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var items []struct {
		IPRange string `json:"ipRange"`
	}
	_ = json.Unmarshal(data, &items)
	var out []string
	for _, it := range items {
		if it.IPRange != "" {
			out = append(out, it.IPRange)
		}
	}
	return out
}

// ===== 进度行解析 =====
//
// 引擎进度行有两代文案（老版带英文括号、新版全中文），节点要同时认：
//   老：`[自研引擎] 进度 45% (4500/10000) [3s:6s] 613探针/秒 开放 2 已识别 2`
//   新：`[自研引擎] 扫描中 45%（4500/10000 探针，已用 3s，剩余 6s）｜613 探针/秒｜开放端口 2 个，已识别 2 个`
// 直接写在调用处会导致同一个正则匹配不到另一代文案，抽成函数集中一处。

func progPair(line string) (int, int, bool) {
	p, ok := progParseOnce(line)
	if !ok || !p.HasPair {
		return 0, 0, false
	}
	return int(p.Done), int(p.Total), true
}

func ppsOf(line string) (float64, bool) {
	p, ok := progParseOnce(line)
	if !ok || !p.HasPPS {
		return 0, false
	}
	return p.PPS, true
}

func openPair(line string) (int, int, bool) {
	p, ok := progParseOnce(line)
	if !ok || !p.HasOpen {
		return 0, 0, false
	}
	return int(p.Open), int(p.Ident), true
}

func pctOf(line string) (int, bool) {
	p, ok := progParseOnce(line)
	if !ok || !p.HasPct {
		return 0, false
	}
	return p.Percent, true
}

func etaOf(line string) int {
	p, ok := progParseOnce(line)
	if !ok || !p.HasEta {
		return 0
	}
	return p.EtaSec
}

// linkSelfCheck 节点侧链路自检：本机到目标的路径上，有没有设备/软件替我们"代答"。
//
// 为什么节点要做这件事而不是平台做：被代答的是**节点到目标**这段路径，
// 平台（中心）的路径完全是另一条。同一张网，中心测出来干净、某个节点测出来脏
// 是很常见的（节点在装了终端安全软件的机器上、或走了不同的出口）。
//
// 判据：对 RFC5737 保留地址（192.0.2.1 / 198.51.100.1，真实网络里不可能有主机）
// 连扫描会用到的端口。任何"连上"的端口都是被代答的，这类端口的结果不可信。
func linkSelfCheck() {
	ports := []int{}
	ports = append(ports, portscan.DefaultAlivePorts...)
	// 再补几个最常用的扫描端口：很多代理只接管 80/443，但也有配了 8080/8443 的
	ports = append(ports, 8080, 8443, 8081, 3128, 1080)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bad, found := portscan.DetectInterceptedPorts(ctx, ports, 500*time.Millisecond)
	linkIntercepted = bad // 供每次单元扫描过滤（节点侧结论比中心侧准）
	if !found {
		log.Printf("[节点] 链路自检：正常（对保留地址 %d 个端口的探测全部不可达，结果可信）", len(ports))
		return
	}
	log.Printf("[节点] ⚠️ 链路自检：端口 %v 被本机/链路上的中间件代答 —— 对不存在的地址也返回『连接成功』", bad)
	log.Printf("[节点] ⚠️ 这些端口的扫描结果不可信（会把不存在的主机判成存活、把关闭的端口判成开放）。")
	// 再判一下是不是 Docker Desktop 自己的代理：容器环境的 80/443 经常先被它接住，
	// 这跟"网络安全设备"是完全不同的两件事，不能让人白查一轮。
	if c, err := (&net.Dialer{Timeout: 1500 * time.Millisecond}).Dial("tcp", "http.docker.internal:3128"); err == nil {
		{
			addr := c.RemoteAddr().String()
			_ = c.Close()
			log.Printf("[节点] ⚠️ 判定：这是 Docker Desktop 的 HTTP 代理（http.docker.internal:3128 → %s），"+
				"不是网络里的设备。扫描结果在 80/443 上不可信。", addr)
			log.Printf("[节点] ⚠️ 修复：Docker Desktop → Settings → Resources → Proxies，" +
				"关闭 “Use system proxy” 或清空 Manual proxy，Apply & restart 后重启节点。")
			return
		}
	}
	log.Printf("[节点] ⚠️ 排查方向：本机是否装了 VPN/零信任/终端安全客户端（它们会对 HTTP(S) 做透明代理），" +
		"或节点所在网段的防火墙是否开了 HTTP 代理。平台侧已自动剔除这些端口。")
}
