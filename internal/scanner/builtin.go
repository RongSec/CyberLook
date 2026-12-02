package scanner

// 自研扫描引擎（v0.0.27 起平台唯一引擎，TscanPlus 已移除）。
//
// 执行结构 = **流水线并行**：
//
//	portscan.Scan（connect 扫描，固定 worker 池 = Options.Concurrency）
//	   │  OnOpen：发现开放端口即投递
//	   ▼
//	identCh ──► svcid.Identify 工作池（默认 每核 4 路、8~32，可 IDENT_CONCURRENCY 覆盖）
//	                │ 识别完成
//	                ▼
//	              聚合器（独占 flushBuf）：攒满 200 条或 300ms 未发 → flush
//	                     flush = 累积 all + 审计库旁路写 + onResult(batch) 回调
//
// 扫描结束（或 ctx 取消）后：close(identCh) → 识别池排空 → close(resCh) →
// 聚合器收尾 flush。**部分结果照常回调**（取消不丢已拿到的数据）。
// 返回 []ScanResult 语义与旧版一致，agent 端 postResults 逻辑原样复用。

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"asset-platform/internal/similarity"
	"asset-platform/internal/target"
	"github.com/RongSec/CyberLook-Scan/portscan"
	"github.com/RongSec/CyberLook-Scan/svcid"
)

// BuiltinRulesDir 规则目录（可用 SCAN_RULES_DIR 覆盖）
func BuiltinRulesDir() string {
	if p := os.Getenv("SCAN_RULES_DIR"); p != "" {
		return p
	}
	return "data/fingerprint"
}

// ===== 规则/探针索引包级缓存 =====
// 全量载入 FingerprintHub（web 3450 + service 11938）约 1.4s，
// 以前每次 RunBuiltinPortScan 都重新 Load+BuildServiceProbes；缓存后只有首次付代价。
// 失效条件：SCAN_RULES_DIR 逗号列表命中的任一脚本文件 mtime 变化（rules-update 换库后自动重载）。

type ruleCacheEntry struct {
	rules  *svcid.RuleSet
	probes *svcid.ProbeIndex
	sum    string // 命中文件的路径+mtime 指纹
}

var ruleCache sync.Map // rulesDir -> *ruleCacheEntry

// interceptedPorts 返回"被链路中间件接管的端口"（10 分钟缓存）。
//
// 为什么必须有这一步：实测该环境对 192.0.2.1（保留地址）连 80/443 会 1ms "成功"，
// 说明有设备在替所有地址完成 TCP 握手。不识别的话扫描结果里 80/443 会显示
// "全网开放"，存活探测会报出 8800 台并不存在的"存活主机"。
var (
	interceptMu      sync.Mutex
	interceptPorts   []int
	interceptAt      time.Time
	interceptChecked bool
)

func interceptedPorts(probePorts []int) []int {
	interceptMu.Lock()
	defer interceptMu.Unlock()
	if interceptChecked && time.Since(interceptAt) < 10*time.Minute {
		return interceptPorts
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	bad, found := portscan.DetectInterceptedPorts(ctx, probePorts, 400*time.Millisecond)
	interceptChecked = true
	interceptAt = time.Now()
	interceptPorts = bad
	if found {
		log.Printf("[中间件] 检测到 %d 个端口被链路设备代答（对保留地址也返回连接成功）：%v —— 这些端口不参与扫描与存活判定",
			len(bad), bad)
	}
	return interceptPorts
}

// pickIntercepted 优先用节点自检的结论，没有才用中心侧探测的结果。
// 被代答的是"节点→目标"这段链路，节点自己最清楚；中心只覆盖"中心→目标"。
func pickIntercepted(nodeReported []int, ports []int) []int {
	if len(nodeReported) > 0 {
		return nodeReported
	}
	return interceptedPorts(ports)
}

// perHostPPS 单目标探针速率上限（探针/秒）。0 表示不限制。
// 300 是折中：常见防火墙每目的 IP 的 SYN 限速在 100~1000pps，
// 300 既不会触发丢弃，扫一台 65535 端口也只要约 3.5 分钟。
func perHostPPS() int {
	if v := os.Getenv("SCAN_PER_HOST_PPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 300
}

// engineParamOnce 让"扫描参数"那一行**每个任务**打一次（队列模式每单元都会调进来）。
//
// 为什么按任务而不是按进程：进程级 once 的话，节点重启后只有第一个任务能看到参数行，
// 之后的任务在终端里完全没有"这次用什么并发/超时/识别"的记录，排查时要翻启动日志。
// 键取 ProjectID 里的会话号（agent-q-<session>-<ip>）；单机直接跑（无 ProjectID）用 "default"。
var (
	engineParamMu   sync.Mutex
	engineParamSeen = map[string]bool{}
)

// paramLineOwner 从 ProjectID 里取"任务"标识（队列：agent-q-<session>-<ip> → q<session>）。
func paramLineOwner(projectID string) string {
	if projectID == "" {
		return "default"
	}
	const prefix = "agent-q-"
	if strings.HasPrefix(projectID, prefix) {
		rest := projectID[len(prefix):]
		if i := strings.IndexByte(rest, '-'); i > 0 {
			return "q" + rest[:i]
		}
	}
	return projectID
}

// ruleLoadMu 串行化规则载入。
// 作用：K 路单元同时首次进来时，避免 N 个 goroutine 各自解析同一份 11MB JSON
// （实测 K=16 时 16 份同时解析直接把 CPU 打满、75s 零完成）。后到的 goroutine
// 拿到锁后直接命中缓存返回，代价只有一次加锁。
var ruleLoadMu sync.Mutex

// loadRulesCached 载入并缓存规则集与主动探针索引。
// 并发下可能重复构建，但结果幂等，sync.Map 覆盖写安全。
func loadRulesCached(paths string) (*svcid.RuleSet, *svcid.ProbeIndex, error) {
	ruleLoadMu.Lock()
	defer ruleLoadMu.Unlock()
	sum, err := ruleFilesFingerprint(paths)
	if err != nil {
		return nil, nil, err
	}
	if v, ok := ruleCache.Load(paths); ok {
		e := v.(*ruleCacheEntry)
		if e.sum == sum {
			return e.rules, e.probes, nil
		}
	}
	rs, err := svcid.Load(paths)
	if err != nil {
		return nil, nil, err
	}
	e := &ruleCacheEntry{rules: rs, probes: rs.BuildServiceProbes(), sum: sum}
	ruleCache.Store(paths, e)
	return e.rules, e.probes, nil
}

// ruleFilesFingerprint 对逗号分隔路径列表命中的全部规则文件生成 mtime 指纹
// （与 svcid.collectRuleFiles 的收集口径一致：目录 glob / 直接给文件）。
func ruleFilesFingerprint(paths string) (string, error) {
	var b strings.Builder
	n := 0
	for _, raw := range strings.Split(paths, ",") {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		fi, e := os.Stat(p)
		if e != nil {
			return "", fmt.Errorf("规则路径 %s 不可用: %w", p, e)
		}
		var files []string
		if fi.IsDir() {
			w, _ := filepath.Glob(filepath.Join(p, "web_fingerprint_v4*.json"))
			s, _ := filepath.Glob(filepath.Join(p, "service_fingerprint_v4*.json"))
			files = append(files, w...)
			files = append(files, s...)
		} else {
			files = []string{p}
		}
		for _, f := range files {
			st, e2 := os.Stat(f)
			if e2 != nil {
				continue
			}
			fmt.Fprintf(&b, "%s|%d|", f, st.ModTime().UnixNano())
			n++
		}
	}
	if n == 0 {
		return "", fmt.Errorf("路径列表 %s 中没有规则文件", paths)
	}
	return b.String(), nil
}

// identWorkers 识别工作池并发（env IDENT_CONCURRENCY 可配）。
//
// 旧默认写死 32：识别这一步要抓 banner / HTTP 正文再跑上万条指纹正则，是**纯 CPU**；
// 4 核混部机器上 32 路并发自己就能把整机 CPU 吃满，同机的平台 web 被饿死
// （v0.0.50 实测：扫描一开页面打不开）。现在默认随核数走：每核 4 路，下限 8、上限 32，
// 4 核 → 16、8 核 → 32，2 核 → 8。要压回去用 IDENT_CONCURRENCY。
func identWorkers() int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("IDENT_CONCURRENCY"))); err == nil && v > 0 && v <= 512 {
		return v
	}
	n := runtime.NumCPU() * 4
	if n < 8 {
		n = 8
	}
	if n > 32 {
		n = 32
	}
	return n
}

// flushBatchSize / flushInterval 聚合器参数：攒满即发、最多憋 300ms
const (
	flushBatchSize = 200
	flushInterval  = 300 * time.Millisecond
)

// RunBuiltinPortScan 用自研引擎跑一轮流式扫描。
// onResult 会被**多次**调用（每 flush 一批，批次 ≤200 条），返回值为全量累积结果。
// opts.ProjectID 同时作为审计库 Project 键与调控句柄键。
func RunBuiltinPortScan(targets, excludes []string, opts ScanOptions, logFn LogFunc, onResult func([]ScanResult)) ([]ScanResult, error) {
	// 调控句柄**入口即注册**（取消唯一入口 StopScan；暂停/调速同一 Controls。
	// 先注册再干任何慢活——目标展开/规则载入——调用方重试必然命中，无竞态）。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 共享限速器（队列多 worker 模式）：K 路扫描共用一份许可池，
	// 由调用方初始化并负责 SetLimit/SetTimeoutMs，这里**不再覆盖**，
	// 否则后启动的单元会把全局并发改回自己的 thread。
	shared := opts.Ctrl != nil
	var ctrl *portscan.Controls
	if shared {
		ctrl = opts.Ctrl
	} else {
		ctrl = portscan.NewControls(4096, 1500) // 初值随后按任务参数 SetLimit/SetTimeoutMs 校正
	}
	if opts.ProjectID != "" {
		registerScan(opts.ProjectID, &scanHandle{cancel: cancel, ctrl: ctrl})
		defer unregisterScan(opts.ProjectID)
	}

	ips := target.Resolve(targets, excludes)
	if len(ips) == 0 {
		return nil, fmt.Errorf("目标展开后为空")
	}

	portSpec := opts.Ports
	if portSpec == "" {
		portSpec = "top100" // 与历史默认 Top100 对齐
	}
	ports, err := portscan.ParsePorts(portSpec)
	if err != nil {
		return nil, err
	}


	conc := opts.Thread
	if conc <= 0 || conc > 8192 {
		conc = 1500
	}
	// 超时单位兼容：agent 侧传毫秒（task.Timeout*1000），本地任务路径历史上按秒传。
	// <100 视为秒，自动换算；这样两条路径都不用改调用方。
	timeoutMs := opts.Timeout
	if timeoutMs > 0 && timeoutMs < 100 {
		timeoutMs *= 1000
	}
	if timeoutMs <= 0 {
		timeoutMs = 1500
	}
	// 按任务参数校正调控句柄初值（此后 /control 可继续动态改）；
	// 共享限速器时由持有者初始化，这里只读不写。
	if !shared {
		ctrl.SetLimit(conc)
		if timeoutMs >= portscan.MinTimeoutMs {
			ctrl.SetTimeoutMs(timeoutMs)
		}
	}

	// ===== ScanOptions 语义映射 =====
	// Modules: "port" 只扫端口；"port,url" 或空 → 额外做 HTTP/服务识别
	// Finger:  "tiny" 不做主动探针；"all"/空 → 全量（含主动探针）
	modules := strings.ToLower(strings.TrimSpace(opts.Modules))
	wantIdent := modules == "" || strings.Contains(modules, "url") || strings.Contains(modules, "finger")
	fullFinger := opts.Finger == "" || strings.Contains(strings.ToLower(opts.Finger), "all")

	// ===== 规则（缓存载入；失败降级为纯端口扫描）=====
	//
	// 只在真的要识别时载入：FingerprintHub 全量是 11MB JSON（首次解析约 1.4s）。
	// 队列模式下节点会并行跑 K 个单元，若每个纯端口扫描的单元都去 loadRulesCached，
	// 首轮就是 K 个 goroutine 同时解析同一份 11MB 规则（CPU/内存被打满），
	// 表现为"单元领了但迟迟不出结果"（实测 K=16、纯端口任务时日志只有「领取成功」
	// 完全没有引擎行，75s 零完成）。纯端口扫描本来就不需要规则 —— 直接跳过。
	var rs *svcid.RuleSet
	var probes *svcid.ProbeIndex
	if wantIdent {
		if r, p, e := loadRulesCached(BuiltinRulesDir()); e == nil {
			rs, probes = r, p
		} else {
			logf(logFn, "[自研引擎] 规则载入失败，仅做端口扫描："+e.Error())
		}
	}
	identOpt := svcid.IdentOptions{Rules: rs, Probes: probes}
	if !fullFinger {
		identOpt.Probes = nil // tiny：只用规则/被动探针，不发主动探针
	}
	if !wantIdent {
		identOpt.Rules = nil
		identOpt.Probes = nil
	}
	workers := identWorkers()
	if !wantIdent || rs == nil {
		workers = 0 // 无识别：开放端口直接进聚合器
	}

	total := int64(len(ips)) * int64(len(ports))
	// 这行描述的是"本次调用的扫描参数"，队列模式下每个 IP 单元都会进来一次，
	// 984 个单元就是 984 行一模一样的内容，把终端刷得看不见真东西。
	// 参数在同一进程里基本恒定，只在第一次打印。
	// 参数行与单独跑二进制（cmd/cyberlook-scan）共用 portscan.FormatParamsLine：
	// 同一个任务在两个入口的日志必须长得一样，否则对照排查要多做一次翻译。
	owner := paramLineOwner(opts.ProjectID)
	engineParamMu.Lock()
	firstForTask := !engineParamSeen[owner]
	if firstForTask {
		engineParamSeen[owner] = true
	}
	engineParamMu.Unlock()
	if firstForTask {
		logf(logFn, portscan.FormatParamsLine(portscan.ReportParams{
			Concurrency: conc, TimeoutMs: timeoutMs,
			Identify: workers > 0, IdentWorkers: workers, FullFinger: fullFinger,
			Targets: len(ips), Ports: len(ports),
		}))
	}

	// ===== 审计库（仅 agent 进程启用；旁路，建库失败只记日志不中断扫描）=====
	audit := newAuditWriter(opts.ProjectID, logFn)
	if audit != nil {
		defer audit.Close()
	}

	// ===== 流水线 =====
	var (
		allMu      sync.Mutex
		all        = make([]ScanResult, 0, 256)
		identified atomic.Int64 // 真的拿到产品/标题的端口数（"识别"口径）
		processed  atomic.Int64 // 进过识别池的端口数（"已处理"口径）
	)
	identCh := make(chan portscan.Result, 4096)
	resCh := make(chan ScanResult, 1024)

	var identWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		identWG.Add(1)
		go func() {
			defer identWG.Done()
			for op := range identCh {
				resCh <- mapService(safeIdentify(ctx, op, identOpt))
			}
		}()
	}

	// 聚合器：flushBuf 由它**独占**（主协程只在它退出后读 all，无竞争）
	var aggWG sync.WaitGroup
	aggWG.Add(1)
	go func() {
		defer aggWG.Done()
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		var buf []ScanResult
		var flushed int64
		flush := func() {
			if len(buf) == 0 {
				return
			}
			batch := buf
			buf = nil
			allMu.Lock()
			all = append(all, batch...)
			allMu.Unlock()
			if audit != nil {
				audit.WriteBatch(batch)
			}
			if onResult != nil {
				onResult(batch)
			}
			flushed += int64(len(batch))
			logProgressLine(logFn, fmt.Sprintf("[自研引擎] 上报批次 %d 条（累计 %d）", len(batch), flushed))
		}
		for r := range resCh {
			processed.Add(1)
			// "识别 N 个"必须是"真的拿到了产品指纹"，不能是"进过识别池"。
			// 之前用同一个计数器，12 个端口指纹全空也会显示"识别 12 个"，
			// 看日志的人会误以为识别成功了（实测 13076/13200 条指纹为空）。
			if r.Mid != "" || r.Fingerprint != "" || r.Title != "" {
				identified.Add(1)
			}
			buf = append(buf, r)
			if len(buf) >= flushBatchSize {
				flush()
				t.Reset(flushInterval)
				continue
			}
			select {
			case <-t.C:
				flush()
			default:
			}
		}
		flush() // resCh 关闭 = 全部结果已投递，收尾
	}()

	// ===== 扫描（发现即投喂识别池）=====
	t0 := time.Now()
	var lastProgNs atomic.Int64
	lastProgNs.Store(t0.UnixNano())
	st, serr := runStreamingScan(ctx, ctrl, ips, ports, conc, timeoutMs, workers, opts.InterceptedPorts, identCh, resCh, logFn,
		func(done, tot, open int64) {
			// 每秒 ≤1 次进度行
			now := time.Now().UnixNano()
			prev := lastProgNs.Load()
			if now-prev < int64(time.Second) || !lastProgNs.CompareAndSwap(prev, now) {
				return
			}
			emitProgress(logFn, done, tot, open, identified.Load(), time.Since(t0))
		})

	// 收尾顺序：扫描已返回（OnOpen 全部结束）→ 关识别输入 → 识别池排空 → 关结果流
	close(identCh)
	identWG.Wait()
	close(resCh)
	aggWG.Wait()

	elapsed := time.Since(t0)
	allMu.Lock()
	out := append([]ScanResult(nil), all...)
	all = nil // 立刻放开第二份：out 已独立，保留 all 等于结果集占两倍内存
	allMu.Unlock()
	// "开放 N 个"要用**实际产出的结果条数**，不能用引擎的原始计数：
	// 全端口应答主机（如 198.18.48.30）引擎会报 65535，而平台只保留前 256 条，
	// 两个数字对不上，看日志的人会以为结果丢了一半。
	logProgressLine(logFn, portscan.FormatDoneLine(portscan.ReportDone{
		Probes: st.Probes, Total: total, Elapsed: elapsed,
		Open: int64(len(out)), Ident: identified.Load(),
	}))
	if st.LocalResErrs > 0 {
		// 智能调速的信号源：EMFILE 出现说明在途数已越过本机 fd 能力。
		AtomicAddLocalRes(st.LocalResErrs)
		// 少量本地资源错误（低于整轮判废阈值）：结果仍可用，但必须留痕——
		// 这类错误以前会被当成"端口关闭"，是最难发现的假阴性来源。
		if serr != nil {
			logf(logFn, fmt.Sprintf("[自研引擎] 本地 fd/资源不足 %d 次，本轮结果不可信，按失败退回队列（请调大 nofile 或调小并发）", st.LocalResErrs))
		} else {
			logf(logFn, fmt.Sprintf("[自研引擎] 警告：本地 fd/资源不足 %d 次（占 %.3f%%），结果可能有零星漏报，建议调大 nofile 或调小并发",
				st.LocalResErrs, 100*float64(st.LocalResErrs)/float64(max64(st.Probes, 1))))
		}
	}
	if serr != nil {
		// 取消/出错：部分结果已照常 flush 回调 + 落审计库，调用方按 cancelled 语义处理
		return out, serr
	}
	return out, nil
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// runStreamingScan 调 portscan.Scan 并把 OnOpen 接进流水线；返回统计与错误。
// ctrl 为运行期调控句柄（/control 的 pause/resume/limit 直接作用其上）。
func runStreamingScan(ctx context.Context, ctrl *portscan.Controls, ips []string, ports []int,
	conc, timeoutMs, workers int, nodeIntercepted []int,
	identCh chan<- portscan.Result, resCh chan<- ScanResult, logFn LogFunc,
	onProgress func(done, total, open int64)) (portscan.Stats, error) {

	// ===== 全端口应答主机收敛 =====
	//
	// 现象：某些中间设备（SYN 代理/负载均衡/全端口转发的防火墙/蜜罐）对**任意**端口
	// 都回 SYN-ACK，扫描结果就是"这台机器开了 12905 个端口"。
	// 实测 198.18.48.30：从 Kali 直连 12345/23456/34567/45678 全部 connect 成功，
	// 而对照的真实主机同样端口全部关闭。这类结果会：
	//   1) 污染资产表（单台主机贡献 12905 条服务记录，占整库 98%）
	//   2) 让识别池（32 并发）把 CPU 打满，CPU 97% → 智能调速把在途数从 402 压到 350，
	//      其他正常主机跟着变慢
	//   3) 完全不可读：终端里"开放 12905 个"
	// 处理方式：单 IP 开放端口超过阈值后停止采集，并把判定写进日志（保留前 N 个真实端口）。
	maxOpen := maxOpenPerHost()
	// 只对"大端口集"扫描启用收敛：端口集本身小于 1024 时，全开也就是一千条记录，
	// 不会拖垮识别池；而 260 个自定义端口全开完全可能是真实的端口映射设备
	// （单元测试就是这么构造的，触发上限会误杀正常结果）。
	if len(ports) < 1024 {
		maxOpen = 0
	}
	ipIdx := make(map[string]int, len(ips))
	for i, ip := range ips {
		ipIdx[ip] = i
	}
	openCnt := make([]int32, len(ips))
	capped := make([]int32, len(ips))

	_, st, err := portscan.Scan(ctx, ips, ports, portscan.Options{
		Concurrency:   conc,
		Timeout:       time.Duration(timeoutMs) * time.Millisecond,
		ProgressEvery: time.Second,
		Controls:      ctrl,
		// 单目标时的每主机速率上限：扫一台主机的全端口不能把全部并发砸上去，
		// 防火墙对"同一目的 IP 的新建连接"有每秒上限，超了就是静默丢包 → 开着也判关闭。
		// 多目标时引擎靠派发轮转摊薄，这个值不起作用（见 engine scan.go 派发注释）。
		PerHostPPS:       perHostPPS(),
		InterceptedPorts: pickIntercepted(nodeIntercepted, ports),
		OnOpen: func(ip string, port int) {
			if maxOpen > 0 {
				if i, ok := ipIdx[ip]; ok {
					if int(atomic.AddInt32(&openCnt[i], 1)) > maxOpen {
						if atomic.CompareAndSwapInt32(&capped[i], 0, 1) {
							logf(logFn, fmt.Sprintf("[自研引擎] %s 开放端口超过 %d 个，判定为全端口应答/中间设备：后续端口不再识别与入库（前 %d 个已保留）", ip, maxOpen, maxOpen))
						}
						return
					}
				}
			}
			if workers == 0 {
				// 纯端口模式：不进识别池，直接产出裸 TCP 结果
				select {
				case resCh <- ScanResult{IP: ip, Port: port, Protocol: "TCP"}:
				case <-ctx.Done():
				}
				return
			}
			select {
			case identCh <- portscan.Result{IP: ip, Port: port}:
			case <-ctx.Done():
			}
		},
		OnProgress: onProgress,
	})
	return st, err
}

// maxOpenPerHost 单 IP 开放端口上限（env MAX_OPEN_PER_HOST，默认 256，<=0 关闭）。
//
// 256 的依据：真实主机（含装了 IIS + 一堆中间件的 Windows）开放端口量级在几十；
// 超过 256 的只有两类——容器宿主机的随机高位端口段（ephemeral 端口被误判），
// 以及全端口应答的中间设备。前者本来就该收敛，后者必须收敛。
func maxOpenPerHost() int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("MAX_OPEN_PER_HOST"))); err == nil {
		return v
	}
	return 256
}


// safeIdentify 识别单端口。panic 兜底为裸 TCP 结果——识别层任何异常都不能拖垮流水线。
func safeIdentify(ctx context.Context, op portscan.Result, opt svcid.IdentOptions) (sv svcid.Service) {
	defer func() {
		if r := recover(); r != nil {
			sv = svcid.Service{IP: op.IP, Port: op.Port, Protocol: "tcp"}
		}
	}()
	return svcid.Identify(ctx, op.IP, op.Port, opt)
}

// mapService svcid.Service → 平台 ScanResult（字段映射口径与旧版完全一致）
func mapService(sv svcid.Service) ScanResult {
	proto := strings.ToUpper(sv.Protocol)
	if proto == "" {
		proto = "TCP"
	}
	// Title        ← 页面 <title>（无页面时用产品名，供 MergeIdentification 合并）
	// Fingerprint  ← 技术栈（产品+版本），供 MergeFingerprint 合并
	// Banner       ← 协议 banner 原文
	// Response     ← HTTP 响应体（ingestService 用它算页面 SimHash / content_changed）
	// StatusCode   ← HTTP 状态码（变更检测）
	// ContentLength← HTTP 响应体长度（变更检测）
	// OS           ← SMB/RDP 握手拿到的系统信息
	// Mid          ← 中间件/产品（tscan 的 Mid 语义）
	// 不在识别层做"名字像不像产品"的清洗：那是模型的判断，不是正则能穷举的。
	// 引擎原样上报，可疑的交给 AI（见 service/aiident.go）。
	product := strings.TrimSpace(sv.Product)
	title := sv.Title
	if title == "" {
		title = product
	}
	fp := strings.TrimSpace(sv.Fingerprint)
	if fp == "" {
		fp = strings.Join(sv.Evidence, ",")
	}
	// 页面指纹在**节点侧**算：sv.Body 只在本进程内存里存在，上报包里带不出去
	// （Response 标记为 json:"-"），不在这一步算就等于永远没有指纹。
	sim := similarity.Fingerprint(sv.Body)
	return ScanResult{
		PageSimhash:   sim,
		IP:            sv.IP,
		Port:          sv.Port,
		Protocol:      proto,
		Service:       sv.Protocol,
		Banner:        sv.Banner,
		Title:         title,
		Fingerprint:   fp,
		StatusCode:    sv.StatusCode,
		ContentLength: sv.BodyLen,
		Response:      sv.Body,
		OS:            sv.OS,
		Mid:           product,
		Source:        sv.Source,
		NeedAI:        sv.NeedAI,
	}
}



// emitProgress 进度行：兼容 agent 侧解析格式
//
//	「(done/total)」→ portRe；「N%」→ pctRe；「[已用:剩余]」→ etaRe
//	内容含 探针 done/total、当前 pps、开放数、已识别数。
func emitProgress(fn LogFunc, done, total, open, ident int64, elapsed time.Duration) {
	logProgressLine(fn, portscan.FormatProgressLine(portscan.ReportProgress{
		Done: done, Total: total, Open: open, Ident: ident, Elapsed: elapsed,
	}))
}

func max1(v float64) float64 {
	if v < 1 {
		return 1
	}
	return v
}

// portKey 便于日志里展示 ip:port
func portKey(ip string, port int) string {
	return ip + ":" + strconv.Itoa(port)
}

// FingerprintHits 用引擎自带的规则集对一份 HTTP 响应做静态匹配。
//
// 为什么把这一步单独抽出来：扫描流程里的识别是"自己抓包 + 匹配"，而 AI 识别链路
// 已经抓到了最后一跳的完整响应。把同一份响应直接喂给规则集，等于零成本多一份
// 确定性证据（不发请求、不调模型、不受网关影响）。
//
// 实测（45 条真值）：引擎能给结论的约 15 条，其中 Tomcat / IIS / 泛微 / 深信服认证 /
// Sangfor WAF 都对，但也出现过 spring_cloud_config 这种误报（空 title 的 Angular 壳）。
// 所以这里**只产出证据，不做定论**——真正的判断交给识别 agent，规则命中作为
// "参考线索"附在证据最前面。
func FingerprintHits(hdrs, body, title string) []string {
	rs, _, err := loadRulesCached(BuiltinRulesDir())
	if err != nil || rs == nil {
		return nil
	}
	hits := rs.MatchWeb(hdrs, body, title, "", "")
	if len(hits) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, 3)
	for _, h := range hits {
		p := strings.TrimSpace(h.Product)
		if p == "" || seen[strings.ToLower(p)] {
			continue
		}
		seen[strings.ToLower(p)] = true
		out = append(out, fmt.Sprintf("%s(%d)", p, h.Score))
		if len(out) >= 3 {
			break
		}
	}
	return out
}
