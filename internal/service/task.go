package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"asset-platform/internal/config"
	"asset-platform/internal/model"
	"asset-platform/internal/scanner"
	"asset-platform/internal/similarity"
	"asset-platform/internal/target"
	"asset-platform/internal/tasklog"

	"gorm.io/gorm/clause"
)

// 超时（毫秒）：默认 1500ms，允许 50ms ~ 30s。
// 上限 30s 是"单探针"的量级概念——再大就不是调优而是把任务拖死；
// 下限 50ms 只对同机房 LAN 有意义，跨网段基本一定假阴性，但那是用户的判断。
const (
	defaultTimeoutMs = 1500
	minTimeoutMs     = 50
	maxTimeoutMs     = 30000
)

// TimeoutMsOf 取任务的单探针超时（毫秒），并做历史兼容与上下限收敛。
// <100 视为"秒"是给 042 迁移之前的存量数据留的后路，不要在两个地方各写一份。
func TimeoutMsOf(task *model.ScanTask) int {
	if task == nil {
		return defaultTimeoutMs
	}
	return NormalizeTimeoutMs(task.Timeout)
}

// NormalizeTimeoutMs 把外部传进来的超时归一成毫秒（含上下限收敛）。
func NormalizeTimeoutMs(v int) int {
	if v <= 0 {
		return defaultTimeoutMs
	}
	if v < 100 { // 老口径：秒
		v *= 1000
	}
	if v < minTimeoutMs {
		v = minTimeoutMs
	}
	if v > maxTimeoutMs {
		v = maxTimeoutMs
	}
	return v
}

// TaskInput 创建任务输入
type TaskInput struct {
	Name       string
	IPRanges   string
	PortMode   string
	Ports      string
	Cron       string
	TemplateID *uint
	Modules    string
	Engine     string // builtin / tscan
	Finger     string
	Thread     int
	Timeout    int
	NoPing     bool
	AliveProbe bool // 是否先探测存活（默认 true；false=全量直接下发）
	NoSmart    bool
	ExtraArgs  string
	NodeIDs    string
	BatchSize  int // 每批下发的 IP 数（0=默认 100）
}

// CreateTask 创建扫描任务
func CreateTask(in TaskInput) (*model.ScanTask, error) {
	task := model.ScanTask{
		Name: in.Name, IPRanges: in.IPRanges, PortMode: in.PortMode, Ports: in.Ports,
		Cron: in.Cron, Status: "pending", TemplateID: in.TemplateID,
		Modules: in.Modules, Engine: in.Engine, Finger: in.Finger,
		Thread: in.Thread, Timeout: in.Timeout, NoPing: in.NoPing, NoSmart: in.NoSmart,
		AliveProbe: in.AliveProbe,
		ExtraArgs:  in.ExtraArgs, NodeIDs: in.NodeIDs, BatchSize: in.BatchSize,
	}
	if task.Modules == "" {
		task.Modules = "port"
	}
	if task.Finger == "" {
		task.Finger = "tiny"
	}
	if task.Thread == 0 {
		task.Thread = 600
	}
	// 超时统一按毫秒存（历史数据在迁移 042 里已换算）。
	// <100 仍按秒理解：老任务/老客户端传 3 这种值进来时自动换算，
	// 判据与 internal/scanner/builtin.go 的兼容逻辑保持一致，不会重复放大。
	task.Timeout = NormalizeTimeoutMs(task.Timeout)
	// 队列模式创建即固化（重启/翻 USE_IP_QUEUE 不影响已建任务）
	task.QueueMode = UseIPQueue()
	if err := config.DB.Create(&task).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// ListTasks 任务列表（倒序）
func ListTasks(page, size int) ([]model.ScanTask, int64) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 5000 {
		size = 20
	}
	var total int64
	config.DB.Model(&model.ScanTask{}).Count(&total)
	var tasks []model.ScanTask
	config.DB.Order("id desc").Offset((page - 1) * size).Limit(size).Find(&tasks)
	return tasks, total
}

// GetTask 获取单个任务
func GetTask(id uint) (*model.ScanTask, error) {
	var task model.ScanTask
	if err := config.DB.First(&task, id).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// DeleteTask 删除任务及其快照、报告文件
// DeleteTask 删除任务。执行中的任务先走取消广播，等执行方收敛后再删行。
//
// 背景（v0.0.27 实测）：DELETE 只删库时，agent 手上的单元没有任何信号，
// 会把在途单元扫完才停（实测 #123 删除后仍在打 #664 进度 98%），
// 期间上报打到已删除的会话上全是无效请求；节点侧还以为自己"在干活"。
// 所以删除前置一步与停止按钮完全相同的取消链路，等节点真正停下来再删。
func DeleteTask(id uint) error {
	var task model.ScanTask
	_ = config.DB.First(&task, id).Error
	if task.ID != 0 && (task.Status == "running" || task.Status == "paused") {
		deleteTaskCancel(task)
	}
	if task.ID != 0 {
		removeTaskReports(task.ReportPath, taskProjectID(task))
	}
	config.DB.Where("task_id = ?", id).Delete(&model.ScanSnapshot{})
	config.DB.Where("task_id = ?", id).Delete(&model.TaskUnit{})  // 队列单元随任务销毁
	config.DB.Where("task_id = ?", id).Delete(&model.AgentTask{}) // 会话/分片行一并清（否则节点侧残留幽灵分片）
	config.DB.Where("task_id = ?", id).Delete(&model.TaskRun{})   // 运行记录
	CleanPipeline(id)                                             // 清掉内存里的流水线状态
	ClearTaskCtrl(id)
	DropETAState(id)
	queueNotifyOnce.Delete(id)
	DeleteTaskLogs(id)
	return config.DB.Delete(&model.ScanTask{}, id).Error
}

// deleteTaskCancel 删除前停止任务：复用 StopTask 的取消广播（会话置 cancelled →
// agent 心跳拿到 cancelled:true → ≤5s 内 StopScan 并退出该任务的领取循环），
// 然后**等执行方真的松手**（不再有 leased 单元 / 会话不再 running）再返回。
// 最多等 deleteCancelWait；等不到也继续删（宁可留 1 个孤儿上报，也不能卡住删除请求）。
const deleteCancelWait = 8 * time.Second

func deleteTaskCancel(task model.ScanTask) {
	taskID := task.ID
	if err := StopTask(taskID); err != nil {
		log.Printf("[删除] 任务 #%d 取消广播失败（继续删除）: %v", taskID, err)
		return
	}
	deadline := time.Now().Add(deleteCancelWait)
	for time.Now().Before(deadline) {
		var leased int64
		config.DB.Model(&model.TaskUnit{}).
			Where("task_id = ? AND status = ?", taskID, model.UnitLeased).Count(&leased)
		var alive int64
		config.DB.Model(&model.AgentTask{}).
			Where("task_id = ? AND status IN ?", taskID, []string{"pending", "running"}).Count(&alive)
		if leased == 0 && alive == 0 {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	// 超时兜底：把还在 leased 的单元打回 pending、会话强制置 cancelled，避免残留
	now := time.Now()
	config.DB.Model(&model.TaskUnit{}).
		Where("task_id = ? AND status = ?", taskID, model.UnitLeased).
		Updates(map[string]interface{}{"status": model.UnitPending, "node_id": 0, "session_id": 0, "lease_expire": nil, "updated_at": now})
	config.DB.Model(&model.AgentTask{}).
		Where("task_id = ? AND status IN ?", taskID, []string{"pending", "running"}).
		Updates(map[string]interface{}{"status": "cancelled", "message": "任务已删除", "finished_at": now})
	log.Printf("[删除] 任务 #%d 等待执行方收敛超时（%s），已强制回收", taskID, deleteCancelWait)
}

// reportsDir 扫描报告 HTML 的输出目录（原为 TscanClient 工作目录；
// 自研引擎不再写 HTML 报告，这里仅作历史报告的清理锚点，恒为空目录/不存在）
func reportsDir() string {
	if d := os.Getenv("DATA_DIR"); d != "" {
		return filepath.Join(d, "reports")
	}
	return "data/reports"
}

// removeTaskReports 删除任务关联的报告文件（含同名前缀历史文件）
func removeTaskReports(reportPath, projectID string) {
	if reportPath != "" {
		_ = os.Remove(reportPath)
	}
	workDir := reportsDir()
	if projectID != "" {
		matches, _ := filepath.Glob(filepath.Join(workDir, projectID+"-*.html"))
		for _, m := range matches {
			_ = os.Remove(m)
		}
	}
}

// findTaskReport 找任务本次生成的 HTML 报告（取最新）
func findTaskReport(projectID string) string {
	workDir := reportsDir()
	matches, _ := filepath.Glob(filepath.Join(workDir, projectID+"-*.html"))
	if len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	return matches[len(matches)-1]
}

// CleanOldReports 清理 N 天前的扫描报告文件，返回删除数量
func CleanOldReports(days int) int {
	workDir := reportsDir()
	matches, _ := filepath.Glob(filepath.Join(workDir, "*.html"))
	cutoff := time.Now().AddDate(0, 0, -days)
	removed := 0
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(m)
			removed++
		}
	}
	return removed
}

// BatchDeleteTasks 批量删除任务
func BatchDeleteTasks(ids []uint) error {
	// 先把在跑的一次性全部取消（每个任务只发一次广播），再逐个删除：
	// 否则 DeleteTask 内部的"等执行方松手"会按 8s/个串行叠加，批量删 10 个在跑任务要 80s。
	var running []model.ScanTask
	config.DB.Where("id IN ? AND status IN ?", ids, []string{"running", "paused"}).Find(&running)
	for _, t := range running {
		if err := StopTask(t.ID); err != nil {
			log.Printf("[删除] 批量取消任务 #%d 失败（继续）: %v", t.ID, err)
		}
	}
	if len(running) > 0 {
		deadline := time.Now().Add(deleteCancelWait)
		for time.Now().Before(deadline) {
			var leased int64
			config.DB.Model(&model.TaskUnit{}).
				Where("task_id IN ? AND status = ?", ids, model.UnitLeased).Count(&leased)
			var alive int64
			config.DB.Model(&model.AgentTask{}).
				Where("task_id IN ? AND status IN ?", ids, []string{"pending", "running"}).Count(&alive)
			if leased == 0 && alive == 0 {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	for _, id := range ids {
		if err := DeleteTask(id); err != nil {
			return err
		}
	}
	return nil
}

// BatchDeleteAssets 批量删除资产（级联服务/违规/快照）
func BatchDeleteAssets(ids []uint) error {
	for _, id := range ids {
		config.DB.Where("asset_id = ?", id).Delete(&model.Service{})
		config.DB.Where("asset_id = ?", id).Delete(&model.ComplianceResult{})
		config.DB.Where("asset_id = ?", id).Delete(&model.PageSnapshot{})
		if err := config.DB.Delete(&model.Asset{}, id).Error; err != nil {
			return err
		}
	}
	return nil
}

// ExecuteTask 执行扫描任务：调自研引擎（流式）→ 结果入库（快照/服务/资产）
// StopTask 停止任务：取消本机扫描，节点分片标记取消（agent 心跳收到 cancelled 后取消本机扫描）
// v0.0.27 队列任务取消口径（用户拍板）：status=failed + error=「已取消（部分结果已入库）」，
// 在扫单元由 agent 保留部分结果后停；未领单元留在 pending（重跑可续）。
func StopTask(taskID uint) error {
	var task model.ScanTask
	if err := config.DB.First(&task, taskID).Error; err != nil {
		return err
	}
	now := time.Now()
	if task.QueueMode {
		// 本机队列循环：命中当前在扫单元句柄（ProjectID=任务名，本机串行单句柄）
		scanner.StopScan(taskProjectID(task))
		// 节点会话行全部置 cancelled：agent 心跳收到 cancelled → 停当前单元、退出领取循环
		config.DB.Model(&model.AgentTask{}).
			Where("task_id = ? AND batch_no = 0 AND status IN ?", taskID, []string{"pending", "running"}).
			Updates(map[string]interface{}{"status": "cancelled", "message": "已取消（部分结果已入库）", "finished_at": now})
		// 正在 leased 的单元打回 pending（执行方已停或即将停，不必等 reaper；
		// 若 agent 慢半拍仍在上报，ReportUnit 条件更新命中不到 leased 行会静默忽略）
		config.DB.Model(&model.TaskUnit{}).
			Where("task_id = ? AND status = ?", taskID, model.UnitLeased).
			Updates(map[string]interface{}{
				"status": model.UnitPending, "node_id": 0, "session_id": 0,
				"lease_expire": nil, "updated_at": now,
			})
		ClearTaskCtrl(taskID)
		DropETAState(taskID)
		FinishTaskRun(taskID, "failed")
		tasklog.AppendTS(taskID, "[队列] 任务已取消：部分结果已入库，未完成单元保留在队列（重跑续扫）")
		return config.DB.Model(&model.ScanTask{}).Where("id = ?", taskID).Updates(map[string]interface{}{
			"status": "failed", "error": "已取消（部分结果已入库）", "finished_at": now,
		}).Error
	}
	scanner.StopScan(taskProjectID(task))
	// 停止时把未结束的分片统一置为 cancelled 并补结束时间，
	// 否则它们会一直挂在 running，主任务永远不收敛
	config.DB.Model(&model.AgentTask{}).
		Where("task_id = ? AND status IN ?", taskID, []string{"pending", "running"}).
		Updates(map[string]interface{}{"status": "cancelled", "message": "已手动停止", "finished_at": now})
	// 取消终态统一口径（与队列路径一致）：status=failed + error="已取消（部分结果已入库）"。
	// 不能是 done/成功，也不能只写 "stopped" 让迟到事件把它翻回 done。
	ClearTaskCtrl(taskID)
	FinishTaskRun(taskID, "failed")
	tasklog.AppendTS(taskID, "[调度] 任务已取消：部分结果已入库")
	return config.DB.Model(&task).Updates(map[string]interface{}{
		"status": "failed", "error": "已取消（部分结果已入库）", "finished_at": now,
	}).Error
}

func ExecuteTask(taskID uint) error {
	var task model.ScanTask
	if err := config.DB.First(&task, taskID).Error; err != nil {
		return err
	}
	// v0.0.27 本机队列路径：queue_mode 已固化或全局开关开启 → 进程内消费租约队列
	// （claim→单 IP 扫描→回报→再 claim），与 agent 路径同构；旧单机整段扫描退役。
	if task.QueueMode || UseIPQueue() {
		return ExecuteTaskQueue(taskID)
	}
	now := time.Now()
	config.DB.Model(&task).Updates(map[string]interface{}{"status": "running", "started_at": now})
	tasklog.Clear(task.ID)
	targets := parseTargets(task.IPRanges)
	tasklog.AppendTS(task.ID, "[本机] 收到任务「%s」，共 %d 个目标段，开始执行", task.Name, len(targets))
	ports := task.Ports
	switch task.PortMode {
	case "top100":
		ports = "" // 默认 Top100（引擎空串即 Top100）
	case "all":
		ports = "1-65535"
	}

	opts := scanner.ScanOptions{
		ProjectID: taskProjectID(task),
		Modules:   task.Modules, Finger: task.Finger,
		Ports: ports, Thread: task.Thread, Timeout: task.Timeout, // 毫秒（只由任务决定超时）
		NoPing: task.NoPing, NoSmart: task.NoSmart,
		ExtraArgs: task.ExtraArgs,
	}
	// 引擎选择：字段保留兼容老任务数据；v0.0.27 起引擎唯一（自研），路由已收敛
	if task.Engine != "" {
		opts.Engine = task.Engine
	}
	// 本地执行路径：取消由 StopTask → scanner.StopScan(taskProjectID) 直接命中
	// （同 ProjectID）；暂停/调速由下面的轮询器 1.5s 投影到同一 Controls 句柄。
	stopPoll := make(chan struct{})
	defer close(stopPoll)
	go func() {
		t := time.NewTicker(1500 * time.Millisecond)
		defer t.Stop()
		appliedPaused := false
		for {
			select {
			case <-stopPoll:
				return
			case <-t.C:
				cmd := TaskCtrlSnapshot(task.ID)
				switch {
				case cmd.Paused && !appliedPaused:
					if scanner.ControlScan(opts.ProjectID, scanner.ScanCtl{Action: "pause"}) {
						tasklog.AppendTS(task.ID, "[调控] 本机扫描已挂起（许可清零，在途探针自然结束）")
						appliedPaused = true
					}
				case !cmd.Paused && appliedPaused:
					if scanner.ControlScan(opts.ProjectID, scanner.ScanCtl{Action: "resume"}) {
						tasklog.AppendTS(task.ID, "[调控] 本机扫描已恢复")
						appliedPaused = false
					}
				}
				if !cmd.Paused && cmd.Action == "limit" && (cmd.Concurrency > 0 || cmd.TimeoutMs > 0) {
					scanner.ControlScan(opts.ProjectID, scanner.ScanCtl{
						Action: "limit", Concurrency: cmd.Concurrency, TimeoutMs: cmd.TimeoutMs})
				}
			}
		}
	}()
	results, err := scanner.RunPortScan(targets, ExcludeRangeStrings(), opts, func(line string, isProgress bool) {
		if isProgress {
			tasklog.SetProgress(task.ID, line)
		} else {
			tasklog.Append(task.ID, line)
		}
	}, ingestServicesLive)
	if err != nil {
		tasklog.Append(task.ID, "[错误] "+err.Error())
		tasklog.SetProgress(task.ID, "")
		status := "failed"
		// 取消（StopTask/调控取消）导致的提前结束按 stopped 收敛，部分结果保留
		if errors.Is(err, context.Canceled) {
			status = "stopped"
			tasklog.AppendTS(task.ID, "[本机] 扫描已取消，保留部分结果 %d 条", len(results))
		}
		config.DB.Model(&task).Updates(map[string]interface{}{"status": status, "finished_at": time.Now()})
		return err
	}
	tasklog.SetProgress(task.ID, "") // 扫描结束清空进度条
	ClearTaskCtrl(task.ID)           // 执行收敛：内存调控态归零（rerun 用干净状态）
	if err := ingestResults(task.ID, results); err != nil {
		config.DB.Model(&task).Updates(map[string]interface{}{"status": "failed", "finished_at": time.Now()})
		return err
	}
	// 活跃 / 睡眠结算（每次扫描完毕计一次，不删除任何记录）
	expanded := target.Resolve(targets, ExcludeRangeStrings())
	SettleActivity(task.ID, expanded, results)
	// 注意：扫描结束后不再自动跑合规检测。合规结果只由「合规检测」页手动触发产生
	//（手动检测会对端口做实连确认），避免用陈旧扫描数据刷出一堆假违规。
	// 记录本次报告文件
	reportPath := findTaskReport(taskProjectID(task))
	tasklog.AppendTS(task.ID, "[本机] 扫描完成，共 %d 条结果", len(results))
	config.DB.Model(&task).Updates(map[string]interface{}{
		"status": "done", "finished_at": time.Now(), "report_path": reportPath,
	})
	return nil
}

// taskProjectID 生成 -pr 项目名（用任务名，空则回退任务 ID）
func taskProjectID(task model.ScanTask) string {
	name := strings.TrimSpace(task.Name)
	if name == "" {
		return strconv.Itoa(int(task.ID))
	}
	return name
}

// parseTargets 解析 IP 范围输入（逗号/换行分隔）
func parseTargets(input string) []string {
	fields := strings.FieldsFunc(input, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' ||
			r == '\n' || r == '\r' || r == ' ' || r == '\t' || r == '、'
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

// ingestService 单个服务 upsert + 确保资产存在（不写快照）
func ingestService(ip string, p scanner.ScanResult, taskID uint) {
	now := time.Now()
	isWeb := strings.HasPrefix(strings.ToUpper(p.Protocol), "HTTP")

	var asset model.Asset
	// 主归属口径：同一 IP 多条归属时取 id 最小的那条（= 资产总览列表第一行），
	// 服务的 asset_id 一律指向它，端口弹窗里也按这个口径标注「主归属」。
	// 同理用 Find+Limit：首次出现的主机是常态，First 未命中会打一条
	// "record not found"，一次全量扫描能刷出上千条。
	assetRes := config.DB.Where("ip = ?", ip).Order("id").Limit(1).Find(&asset)
	if assetRes.Error != nil {
		return
	}
	if assetRes.RowsAffected == 0 {
		// 主机资产不需要确认（默认已登记）；仅发现 web 服务才进入待处置
		status := "confirmed"
		if isWeb {
			status = "pending"
		}
		asset = model.Asset{IP: ip, Source: "scan", Status: status}
		if err := config.DB.Create(&asset).Error; err != nil {
			log.Printf("[入库] 资产 %s 创建失败: %v", ip, err)
		}
		config.DB.Where("ip = ?", ip).Order("id").Limit(1).Find(&asset)
	} else if isWeb && asset.Owner == "" && asset.SystemName == "" &&
		asset.Status == "confirmed" && asset.ConfirmedTitle == "" {
		// 已有主机记录，后发现的 web 服务且尚未标注 → 转入待处置
		config.DB.Model(&asset).Update("status", "pending")
		asset.Status = "pending"
	}
	var svc model.Service
	// 用 Find+Limit 而不是 First：新端口（服务表里还没有这一行）是**常态**，
	// First 未命中会先打一条 "record not found"，全量扫描时每个新端口一条，
	// 日志被这一类"正常未命中"刷满，真正的错误反而看不见。
	res := config.DB.Where("ip = ? AND port = ?", ip, p.Port).Limit(1).Find(&svc)
	notFound := res.RowsAffected == 0

	// 指纹：优先 urlscan 的指纹，回退 banner
	fpStr := p.Fingerprint
	if fpStr == "" {
		fpStr = p.Banner
	}

	// 页面内容指纹：节点侧已算好（p.PageSimhash）；老 agent 不传时退回用响应体算。
	// 服务端拿不到响应体（json:"-"）时这里是 0，判定会退回标题语义层。
	fp := p.PageSimhash
	if fp == 0 {
		fp = similarity.Fingerprint(p.Response)
	}

	// ===== 新旧识别合并 =====
	// 旧值：上次扫描的 title/fingerprint
	prevTitle := ""
	prevFP := ""
	if !notFound {
		prevTitle = svc.Title
		prevFP = svc.Fingerprint
	}

	// 合并 title：**双重判定**（页面指纹 + 标题同义）。
	// 同一套系统只是中英叫法不同（统一管理控制台 ↔ Unified Management Console）
	// 时沿用旧标题、不标变更；只有页面指纹和标题都指向"换了系统"才算变更。
	prevSim := uint64(0)
	if !notFound {
		prevSim = svc.PageSimhash
	}
	mergedTitle, titleSrc, titleChanged := scanner.MergeIdentificationWithSim(prevTitle, p.Title, prevSim, fp)
	if titleChanged && prevTitle != "" {
		// 有变更，保存旧值用于对比
		svc.PrevTitle = prevTitle
	}

	// 响应码/长度变化时留旧值（待处置里展示"旧→新"）
	prevStatus := ""
	prevLen := 0
	if !notFound {
		prevStatus = svc.StatusCode
		prevLen = svc.ContentLength
	}

	// 合并 fingerprint
	mergedFP, _, fpChanged := scanner.MergeFingerprint(prevFP, fpStr)
	if fpChanged && prevFP != "" {
		svc.PrevFingerprint = prevFP
	}

	// 更新后的值
	p.Title = mergedTitle
	fpStr = mergedFP

	isHTTP := strings.HasPrefix(strings.ToLower(p.Protocol), "http")

	// 占位标题照原样入库（v0.0.53 回退 v0.0.52 的置空做法）。
	//
	// v0.0.52 曾把 `502 Bad Gateway` / `Not Found` / `Redirection……` 这类状态文本清成空，
	// 理由是"这不是服务名"。实际使用中这个改法弊大于利：列表上整片空白，运维看不出
	// 这个端口到底是什么状态，反而不如直接看到 `502 Bad Gateway` 直观。
	// 现在的口径：**原文保留**，占位标题只作为"需要 AI 复核"的信号之一，
	// 由研判 agent 判断这页是不是错误页、要不要渲染；识别 agent 拿到名字后自然覆盖。
	placeholder := isHTTP && scanner.PlaceholderTitle(p.Title, p.StatusCode)

	// 是否需要 AI 复核：只对 HTTP(S)（v0.0.52 起），且识别链路真的能跑。
	// 引擎会给 TCP/MSRPC/SMB 这些也打 needAi=true，但识别链路只处理 web——
	// 这些行进了队列就被直接标 checked、什么也不做，白白制造"待识别 6,674 条"的假积压。
	//
	// v1.0.0 起追加 AIIdentifyReady()：没配 LLM 时不再打待办标记。
	// 之前的行为是照打不误，但 worker 因为没 LLM 根本不启动，于是
	// 「待识别 N」永久挂在扫描页上不归零——用户以为在排队，其实永远不会跑。
	needAI := isHTTP && (p.NeedAI || placeholder || strings.TrimSpace(p.Title) == "") && AIIdentifyReady()

	if notFound {
		if err := config.DB.Create(&model.Service{
			AssetID: &asset.ID, IP: ip, Port: p.Port, Protocol: p.Protocol,
			Service: p.Service, Banner: p.Banner, Title: p.Title, Fingerprint: fpStr,
			StatusCode: p.StatusCode, ContentLength: p.ContentLength, PageSimhash: fp,
			PrevTitle: svc.PrevTitle, PrevFingerprint: svc.PrevFingerprint, TitleSource: titleSrc,
			AiNeed: needAI,
			FirstSeen: &now, LastSeen: &now,
			TaskID: taskID, LastTaskID: taskID, // 首次发现归本任务
		}).Error; err != nil {
			// 服务丢失是资产测绘的硬伤，宁可吵也不静默丢
			log.Printf("[入库] 服务 %s:%d 写库失败: %v", ip, p.Port, err)
		}
	} else {
		if prevStatus != p.StatusCode && prevStatus != "" {
			svc.PrevStatusCode = prevStatus
		}
		if prevLen != p.ContentLength && prevLen != 0 {
			svc.PrevContentLength = prevLen
		}
		upd := map[string]interface{}{
			"protocol": p.Protocol, "service": p.Service, "banner": p.Banner,
			"prev_status_code": svc.PrevStatusCode, "prev_content_length": svc.PrevContentLength,
			"title": p.Title, "fingerprint": fpStr, "status_code": p.StatusCode,
			"prev_title": svc.PrevTitle, "prev_fingerprint": svc.PrevFingerprint, "title_source": titleSrc,
			"content_length": p.ContentLength, "page_simhash": fp,
			"last_seen": now, "asset_id": asset.ID, "miss_count": 0,
			"last_task_id": taskID, // 只更新「最近扫到」，不动首次归属
			"ai_need": needAI,
		}
		// 标题真的换了 → 上一次的模型仲裁结论作废（那是针对旧名字对的结论）
		if titleChanged {
			upd["identity_verdict"] = ""
			upd["identity_verdict_note"] = ""
			upd["identity_checked_at"] = nil
			upd["ai_checked_at"] = nil // 新标题要重新过 AI 识别
		}
		if err := config.DB.Model(&svc).Updates(upd).Error; err != nil {
			log.Printf("[入库] 服务 %s:%d 更新失败: %v", ip, p.Port, err)
		}
	}

	// 指纹基线补空缺：端口已确认但基线指纹还是 0（老版本没算过指纹），
	// 这次扫到了就补上——否则「同系统判定」永远缺第二重证据。
	// 与 assets.confirmed_simhash 的补空缺口径一致：只补 0，不覆盖已有基线。
	if svc.Confirmed && svc.ConfirmedSimhash == 0 && fp != 0 {
		config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).
			Update("confirmed_simhash", fp)
		svc.ConfirmedSimhash = fp
	}

	// 识别补全：端口已确认，但基线只是个占位串（HTTP / 404 Not Found / Generic HTTP Server），
	// 这次拿到了真名字 → 静默把基线换成真名字。否则这条会一直挂在待处置的「新变更」里，
	// 而它其实只是"当时没认出来、现在认出来了"。
	if svc.Confirmed && scanner.GenericTitle(svc.ConfirmedTitle) && !scanner.GenericTitle(p.Title) &&
		strings.TrimSpace(mergedTitle) != "" {
		config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).Updates(map[string]interface{}{
			"confirmed_title":   strings.TrimSpace(mergedTitle),
			"confirmed_simhash": fp,
		})
		svc.ConfirmedTitle = strings.TrimSpace(mergedTitle)
	}

	// 内容变更检测：与「确认时的指纹」比对，而不是和台账标题比
	// 台账标题只用于人工识别，允许不准确；真正在意的是页面本身有没有变
	if fp != 0 && asset.ConfirmedSimhash != 0 && similarity.Changed(asset.ConfirmedSimhash, fp, 0) {
		config.DB.Model(&model.Asset{}).Where("id = ?", asset.ID).
			Update("content_changed", true)
		log.Printf("[变更] %s 页面内容发生变化（汉明距离 > %d）", ip, similarity.DefaultThreshold)
	}

	// 合规判定：扫描阶段只做「疑似/违规」标记（纯数据比对，不起连接、不扫指纹），
	// 真正的「确认违规」要等人打开合规页手动一键检测（实连确认）。
	CheckComplianceForService(svc, taskID)

	// AI 识别：web 服务扫到但「标题不清晰」（空 / nginx 默认页 / 欢迎页 / 纯 IP）时，
	// 异步走「规则→AI→浏览器渲染→AI」分级识别，结果写回 title/fingerprint（title_source=ai），
	// 同一任务的识别链路都归到一个会话里，方便在 AI 助手页回溯卡在哪一级。
	// 送不送 AI，由引擎按证据来源给的标记决定（产品名缺失 / 只来自协议名、证书、HTTP 头、标题）。
	// 这里不再用"标题正则判清晰度"做闸门——那既会漏（标题像样但其实是默认页），
	// 也会误伤（合法产品名被当成垃圾）。
	// 已经 AI 判过终态（ai_checked_at 非空）且标题没变的，不再重复送：
	// 之前每次重跑都会把同一批旧服务重新塞进队列，占满「每轮 2000 条」即时额度
	// （12-22 那轮 876 条「已达识别上限，跳过」就是被旧服务刷掉的）。
	if needAI && (notFound || titleChanged || svc.AiCheckedAt == nil) {
		EnqueueAIIdentify(taskID, ip, p.Port)
	}
}

// ingestServicesLive 实时入库（扫描过程中增量 upsert 服务，不写快照）
func ingestServicesLive(results []scanner.ScanResult) {
	for _, r := range results {
		ingestService(r.IP, r, 0)
	}
}

// ingestResults 扫描结果入库：快照 + 服务 + 资产
func ingestResults(taskID uint, results []scanner.ScanResult) error {
	byIP := map[string][]scanner.ScanResult{}
	for _, r := range results {
		byIP[r.IP] = append(byIP[r.IP], r)
	}

	now := time.Now()
	for ip, ports := range byIP {
		// 快照：每个 (task_id, ip) 一行（先有唯一索引 idx_scan_snapshots_task_ip）。
		// 节点扫一个 IP 会按批多次上报结果，之前每批都 INSERT 一条，同一 (task,ip)
		// 飙出几十上百行（85034 行只覆盖 1823 个 (task,ip)，最多单 IP 135 条）——
		// 这里改成按 (task_id, ip) upsert，后一批覆盖前一批的开放端口与时间。
		openPorts, _ := json.Marshal(ports)
		snapshot := model.ScanSnapshot{
			TaskID: taskID, IP: ip, IsAlive: true, OpenPorts: string(openPorts), ScannedAt: now,
		}
		if err := config.DB.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "task_id"}, {Name: "ip"}},
			DoUpdates: clause.AssignmentColumns([]string{"is_alive", "open_ports", "scanned_at"}),
		}).Create(&snapshot).Error; err != nil {
			return err
		}

		// 服务 upsert
		for _, p := range ports {
			ingestService(ip, p, taskID)
		}
	}
	return nil
}
