package model

import "time"

// Asset 资产主表（台账 + 扫描发现，IP 为关联键）
// IP 不再唯一：同一 IP 允许多条归属记录（不同系统/负责人），前端用「单一归属 / 多归属」标注。
type Asset struct {
	ID             uint   `gorm:"primaryKey" json:"id"`
	IP             string `gorm:"column:ip;index" json:"ip"`
	SystemName     string `gorm:"column:system_name" json:"systemName"`
	Owner          string `gorm:"column:owner" json:"owner"`
	Department     string `gorm:"column:department" json:"department"`
	Source         string `gorm:"column:source;default:scan" json:"source"`
	Status         string `gorm:"column:status;default:pending" json:"status"`
	ConfirmedTitle string `gorm:"column:confirmed_title" json:"confirmedTitle"`
	// ConfirmedSimhash 确认时的页面内容指纹（SimHash 64 位），用于判断后续是否改版
	ConfirmedSimhash uint64 `gorm:"column:confirmed_simhash;default:0" json:"-"`
	// ContentChanged 后续扫描发现页面内容实质变化
	ContentChanged bool      `gorm:"column:content_changed;default:false" json:"contentChanged"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

func (Asset) TableName() string { return "assets" }

// ScanTask 扫描任务
type ScanTask struct {
	ID         uint   `gorm:"primaryKey" json:"id"`
	Name       string `gorm:"column:name" json:"name"`
	IPRanges   string `gorm:"column:ip_ranges" json:"ipRanges"` // 换行/逗号分隔的 IP/CIDR/范围
	PortMode   string `gorm:"column:port_mode;default:top100" json:"portMode"`
	Ports      string `gorm:"column:ports" json:"ports"`
	Cron       string `gorm:"column:cron" json:"cron"`
	Status     string `gorm:"column:status;default:pending" json:"status"`
	NodeID     *uint  `gorm:"column:node_id" json:"nodeId"`
	TemplateID *uint  `gorm:"column:template_id" json:"templateId"`
	Modules    string `gorm:"column:modules;default:port" json:"modules"`
	Engine     string `gorm:"column:engine;default:builtin" json:"engine"` // 已废弃：v0.0.27 起引擎唯一（自研）。字段保留兼容存量任务数据，任意值都走自研引擎
	Finger     string `gorm:"column:finger;default:tiny" json:"finger"`
	Thread     int    `gorm:"column:thread;default:600" json:"thread"`
	Timeout    int    `gorm:"column:timeout;default:1500" json:"timeout"` // 单探针超时（毫秒），只由任务决定
	NoPing     bool   `gorm:"column:no_ping" json:"noPing"`
	// AliveProbe 是否先做服务端存活探测（false = 直接把全部目标 IP 规划下发）
	AliveProbe  bool   `gorm:"column:alive_probe" json:"aliveProbe"`
	NoSmart     bool   `gorm:"column:no_smart" json:"noSmart"`
	ExtraArgs   string `gorm:"column:extra_args" json:"extraArgs"`
	ReportPath  string `gorm:"column:report_path" json:"reportPath"`
	BatchSize   int    `gorm:"column:batch_size;default:100" json:"batchSize"`   // 已退役：v0.0.27 IP 租约队列按单 IP 领取；列保留兼容旧任务
	ProbeOffset int    `gorm:"column:probe_offset;default:0" json:"probeOffset"` // 流水线探测进度（已探测到第几个原始 IP）
	TotalIPs    int    `gorm:"column:total_ips;default:0" json:"totalIps"`       // 目标展开后的 IP 总数（用于判断探测是否完成）
	AliveCount  int    `gorm:"column:alive_count;default:0" json:"aliveCount"`   // 存活探测累计命中数
	NodeIDs     string `gorm:"column:node_ids" json:"nodeIds"`                   // ""=本机, "all"=全部节点, "1,2"=指定
	// QueueMode 该任务使用 IP 租约队列（创建时按 USE_IP_QUEUE 开关固化，重启/翻开关不影响在途任务）
	QueueMode bool `gorm:"column:queue_mode;default:false" json:"queueMode"`
	// Error 失败终态摘要（取消=failed+error"已取消"；单元失败等）。done 任务恒空。
	Error      string     `gorm:"column:error;size:512" json:"error"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

func (ScanTask) TableName() string { return "scan_tasks" }

// ScanSnapshot 扫描快照（每次任务 × 每个 IP 一条）
type ScanSnapshot struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	TaskID    uint      `gorm:"column:task_id;index" json:"taskId"`
	IP        string    `gorm:"column:ip" json:"ip"`
	IsAlive   bool      `gorm:"column:is_alive" json:"isAlive"`
	OpenPorts string    `gorm:"column:open_ports;type:jsonb" json:"openPorts"` // JSON 数组字符串
	ScannedAt time.Time `gorm:"column:scanned_at" json:"scannedAt"`
}

func (ScanSnapshot) TableName() string { return "scan_snapshots" }

// Service 应用服务（跨快照聚合）
type Service struct {
	ID            uint   `gorm:"primaryKey" json:"id"`
	AssetID       *uint  `gorm:"column:asset_id" json:"assetId"`
	IP            string `gorm:"column:ip" json:"ip"`
	Port          int    `gorm:"column:port" json:"port"`
	Protocol      string `gorm:"column:protocol" json:"protocol"`
	Service       string `gorm:"column:service" json:"service"`
	Banner        string `gorm:"column:banner" json:"banner"`
	Title         string `gorm:"column:title" json:"title"`
	Fingerprint   string `gorm:"column:fingerprint" json:"fingerprint"`
	StatusCode    string `gorm:"column:status_code" json:"statusCode"`
	ContentLength int    `gorm:"column:content_length;default:0" json:"contentLength"`
	// PageSimhash 当前页面内容指纹（SimHash 64 位）
	PageSimhash uint64 `gorm:"column:page_simhash;default:0" json:"-"`
	// PrevTitle / PrevFingerprint 上次识别的结果（用于对比新旧）
	PrevTitle       string `gorm:"column:prev_title;size:500" json:"prevTitle"`
	PrevFingerprint string `gorm:"column:prev_fingerprint;size:500" json:"prevFingerprint"`
	// 上次的响应码/响应长度（待处置里展示「旧→新」）
	PrevStatusCode    string `gorm:"column:prev_status_code" json:"prevStatusCode"`
	PrevContentLength int    `gorm:"column:prev_content_length" json:"prevContentLength"`
	// TitleSource 标题来源：tscan / fingerprint / ai
	TitleSource string `gorm:"column:title_source;size:20" json:"titleSource"`
	MissCount int `gorm:"column:miss_count;default:0" json:"missCount"`
	// Activity 活跃/睡眠：active 本次扫到过；sleeping 连续 3 次扫不到（不删除记录）
	Activity string `gorm:"column:activity;default:active;index" json:"activity"`
	// LastMissTask 最近一次被计缺席的任务，保证「一次扫描只计一次」
	LastMissTask int64 `gorm:"column:last_miss_task;default:0" json:"-"`
	// LastMissRun 最近一次被计缺席的执行轮次（task_runs.id）：同一任务重跑每一轮都该计数
	LastMissRun int64 `gorm:"column:last_miss_run_id;default:0" json:"-"`
	Confirmed    bool   `gorm:"column:confirmed;default:false" json:"confirmed"`
	// ConfirmedTitle 该端口确认时的标题基线（端口级）。
	// 之前基线只有 assets.confirmed_title 一个值（IP 级），多端口 IP 必然互相误判成"新变更"，
	// 而且按台账确认时对 source=scan 的资产不写基线 → 确认完立刻又变"新变更"，永远确认不掉。
	ConfirmedTitle string     `gorm:"column:confirmed_title" json:"confirmedTitle"`
	// ConfirmedSimhash 确认该端口时的页面指纹（端口级基线，与 ConfirmedTitle 配对）。
	// 「同一套系统」的判定要标题同义 + 页面指纹双证据；只有标题时，
	// 中英两种写法（统一管理控制台 / Unified Management Console）会反复互判成"新变更"。
	ConfirmedSimhash uint64     `gorm:"column:confirmed_simhash;default:0" json:"-"`
	// IdentityVerdict 模型仲裁结论：same / diff / unclear（空=未仲裁）。
	// 规则（指纹+标题同义）判不下来时，由模型拿着两边的名字和证据做兜底判定。
	IdentityVerdict     string     `gorm:"column:identity_verdict;default:''" json:"identityVerdict,omitempty"`
	IdentityVerdictNote string     `gorm:"column:identity_verdict_note;default:''" json:"identityVerdictNote,omitempty"`
	IdentityCheckedAt   *time.Time `gorm:"column:identity_checked_at" json:"identityCheckedAt,omitempty"`
	FirstSeen           *time.Time `gorm:"column:first_seen" json:"firstSeen"`
	LastSeen       *time.Time `gorm:"column:last_seen" json:"lastSeen"`
	TaskID         uint       `gorm:"column:task_id;default:0;index" json:"taskId"`          // 首次发现它的任务
	LastTaskID     uint       `gorm:"column:last_task_id;default:0;index" json:"lastTaskId"` // 最近一次扫到它的任务
	// AiNeed 引擎标记"这条需要 AI 复核"（按证据来源，不按内容正则）
	AiNeed bool `gorm:"column:ai_need;default:false;index" json:"aiNeed"`
	// AiCheckedAt AI 判定时间；为空表示还没判过
	AiCheckedAt *time.Time `gorm:"column:ai_checked_at" json:"aiCheckedAt"`
}

func (Service) TableName() string { return "services" }

// 服务活跃度
const (
	ActivityActive   = "active"
	ActivitySleeping = "sleeping"
)

// HostState 主机级存活状态（每个 IP 一行，判定「主机不存活」用）
type HostState struct {
	IP         string    `gorm:"column:ip;primaryKey" json:"ip"`
	Alive      bool      `gorm:"column:alive;default:true" json:"alive"`
	MissCount  int       `gorm:"column:miss_count;default:0" json:"missCount"`
	LastTaskID int64     `gorm:"column:last_task_id;default:0" json:"lastTaskId"`
	// LastRunID 最近一次已结算的执行轮次（task_runs.id）；同一 run 重复收尾幂等跳过
	LastRunID int64     `gorm:"column:last_run_id;default:0" json:"-"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (HostState) TableName() string { return "host_states" }

// ComplianceRule 合规规则（敏感端口清单）
type ComplianceRule struct {
	ID       uint   `gorm:"primaryKey" json:"id"`
	Name     string `gorm:"column:name" json:"name"`
	Port     int    `gorm:"column:port" json:"port"`
	Protocol string `gorm:"column:protocol;default:tcp" json:"protocol"`
	Enabled  bool   `gorm:"column:enabled;default:true" json:"enabled"`
}

func (ComplianceRule) TableName() string { return "compliance_rules" }

// BastionWhitelist 堡垒机白名单
type BastionWhitelist struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	IP   string `gorm:"column:ip" json:"ip"`
	Note string `gorm:"column:note" json:"note"`
}

func (BastionWhitelist) TableName() string { return "bastion_whitelist" }

// ComplianceResult 合规结果
type ComplianceResult struct {
	ID         uint       `gorm:"primaryKey" json:"id"`
	AssetID    *uint      `gorm:"column:asset_id" json:"assetId"`
	IP         string     `gorm:"column:ip" json:"ip"`
	Port       int        `gorm:"column:port" json:"port"`
	RuleID     *uint      `gorm:"column:rule_id" json:"ruleId"`
	Status     string     `gorm:"column:status;default:violation" json:"status"`
	DetectedAt *time.Time `gorm:"column:detected_at" json:"detectedAt"`
	LastSeen   *time.Time `gorm:"column:last_seen" json:"lastSeen"`
	FixedAt    *time.Time `gorm:"column:fixed_at" json:"fixedAt"`
	TaskID     uint       `gorm:"column:task_id;default:0;index" json:"taskId"`
	LastTaskID uint       `gorm:"column:last_task_id;default:0;index" json:"lastTaskId"`
	// Evidence 一键检测时实连端口抓到的响应（证明"那一刻确实开着"）
	Evidence string `gorm:"column:evidence" json:"evidence"`
	// Label 自定义标签，非空时覆盖显示的规则名（只影响展示，不影响检测匹配）
	Label string `gorm:"column:label" json:"label"`
}

func (ComplianceResult) TableName() string { return "compliance_results" }

// TaskRun 定时任务每次执行的快照（用于「详情」里看历史执行记录）
type TaskRun struct {
	ID            uint       `gorm:"primaryKey" json:"id"`
	TaskID        uint       `gorm:"column:task_id;index" json:"taskId"`
	Status        string     `gorm:"column:status;default:running" json:"status"`
	StartedAt     *time.Time `gorm:"column:started_at" json:"startedAt"`
	FinishedAt    *time.Time `gorm:"column:finished_at" json:"finishedAt"`
	DurationSec   int        `gorm:"column:duration_sec;default:0" json:"durationSec"`
	TotalIPs      int        `gorm:"column:total_ips;default:0" json:"totalIps"`
	AliveIPs      int        `gorm:"column:alive_ips;default:0" json:"aliveIps"`
	AppsFound     int        `gorm:"column:apps_found;default:0" json:"appsFound"`
	AppsNew       int        `gorm:"column:apps_new;default:0" json:"appsNew"`
	Violations    int        `gorm:"column:violations;default:0" json:"violations"`
	ViolationsNew int        `gorm:"column:violations_new;default:0" json:"violationsNew"`
}

func (TaskRun) TableName() string { return "task_runs" }

// PageSnapshot 页面快照
type PageSnapshot struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	AssetID    *uint     `gorm:"column:asset_id" json:"assetId"`
	URL        string    `gorm:"column:url" json:"url"`
	Title      string    `gorm:"column:title" json:"title"`
	ImagePath  string    `gorm:"column:image_path" json:"imagePath"`
	CapturedAt time.Time `gorm:"column:captured_at" json:"capturedAt"`
}

func (PageSnapshot) TableName() string { return "page_snapshots" }

// Node 扫描节点
type Node struct {
	ID            uint       `gorm:"primaryKey" json:"id"`
	Name          string     `gorm:"column:name;uniqueIndex" json:"name"`
	IP            string     `gorm:"column:ip" json:"ip"`
	Token         string     `gorm:"column:token" json:"-"`
	Status        string     `gorm:"column:status;default:offline" json:"status"`
	Timeout       int        `gorm:"column:timeout;default:3000" json:"timeout"`
	Concurrency   int        `gorm:"column:concurrency;default:1000" json:"concurrency"`
	LastHeartbeat *time.Time `gorm:"column:last_heartbeat" json:"lastHeartbeat"`
	TerminalLog   string     `gorm:"column:terminal_log;type:text" json:"-"`
	// TerminalLogAt 终端日志正文最后一次变化的时间（扫描监控用它判断日志是否还在刷新）
	TerminalLogAt *time.Time `gorm:"column:terminal_log_at" json:"terminalLogAt"`
	AgentVersion  string     `gorm:"column:agent_version" json:"agentVersion"`
	Projects      string     `gorm:"column:projects;type:text" json:"projects"` // config.db 里的 project 列表（JSON 数组）
	UpgradeReq    bool       `gorm:"column:upgrade_requested;default:false" json:"upgradeRequested"`
	UninstallReq  bool       `gorm:"column:uninstall_requested;default:false" json:"uninstallRequested"`
	License       string     `gorm:"column:license;type:text" json:"-"` // Tscan License 内容（不下发到前端）
	CreatedAt     time.Time  `json:"createdAt"`
}

func (Node) TableName() string { return "nodes" }

// AgentTask 子任务：一个扫描任务在某个节点上的分片
type AgentTask struct {
	ID         uint       `gorm:"primaryKey" json:"id"`
	TaskID     uint       `gorm:"column:task_id;index" json:"taskId"`
	NodeID     uint       `gorm:"column:node_id;index" json:"nodeId"`
	NodeName   string     `gorm:"column:node_name" json:"nodeName"`
	IPRanges   string     `gorm:"column:ip_ranges" json:"ipRanges"`
	BatchNo    int        `gorm:"column:batch_no;default:0" json:"batchNo"`
	BatchTotal int        `gorm:"column:batch_total;default:0" json:"batchTotal"`
	RetryCount int        `gorm:"column:retry_count;default:0" json:"retryCount"`
	Status     string     `gorm:"column:status;default:pending" json:"status"`
	Total      int        `gorm:"column:total;default:0" json:"total"`
	Scanned    int        `gorm:"column:scanned;default:0" json:"scanned"`
	Progress   int        `gorm:"column:progress;default:0" json:"progress"`
	Message    string     `gorm:"column:message" json:"message"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	// AI 诊断：'' 未诊断 / done 已完成但没被结束 / stalled 真卡死
	// TerminalLog 本分片自己的终端回显（从节点日志里按 [agent-task #id] 过滤出来）
	TerminalLog   string     `gorm:"column:terminal_log;type:text" json:"-"`
	AIVerdict     string     `gorm:"column:ai_verdict" json:"aiVerdict"`
	AIVerdictNote string     `gorm:"column:ai_verdict_note" json:"aiVerdictNote"`
	AIVerdictAt   *time.Time `gorm:"column:ai_verdict_at" json:"aiVerdictAt"`
}

func (AgentTask) TableName() string { return "agent_tasks" }

// User 用户
type User struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Username     string    `gorm:"column:username;uniqueIndex" json:"username"`
	PasswordHash string    `gorm:"column:password_hash" json:"-"`
	Role         string    `gorm:"column:role;default:admin" json:"role"`
	CreatedAt    time.Time `json:"createdAt"`
}

func (User) TableName() string { return "users" }

// IPSegment 网段（机房 → 网段映射）
type IPSegment struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"column:name" json:"name"`
	CIDR        string    `gorm:"column:cidr" json:"cidr"`
	Description string    `gorm:"column:description" json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}

func (IPSegment) TableName() string { return "ip_segments" }

// ExcludeRange 免扫描清单（IP 范围 + 原因）
type ExcludeRange struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	IPRange   string    `gorm:"column:ip_range" json:"ipRange"`
	Reason    string    `gorm:"column:reason" json:"reason"`
	CreatedAt time.Time `json:"createdAt"`
}

func (ExcludeRange) TableName() string { return "exclude_ranges" }

// ScanTemplate 扫描模板（端口 + 工具参数，拼接成 TscanClient 命令）
type ScanTemplate struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Name      string    `gorm:"column:name" json:"name"`
	Modules   string    `gorm:"column:modules;default:port" json:"modules"`
	PortMode  string    `gorm:"column:port_mode;default:top100" json:"portMode"`
	Ports     string    `gorm:"column:ports" json:"ports"`
	Thread    int       `gorm:"column:thread;default:600" json:"thread"` // 并发 -t
	Timeout   int       `gorm:"column:timeout;default:1500" json:"timeout"` // 超时 -time（毫秒）
	NoPing    bool      `gorm:"column:no_ping" json:"noPing"`            // -np 禁用存活探测
	NoSmart   bool      `gorm:"column:no_smart" json:"noSmart"`          // -nosmart 禁用启发式
	Finger    string    `gorm:"column:finger;default:tiny" json:"finger"`
	ExtraArgs string    `gorm:"column:extra_args" json:"extraArgs"` // 额外参数（自由拼接）
	CreatedAt time.Time `json:"createdAt"`
}

func (ScanTemplate) TableName() string { return "scan_templates" }

// Department 组织结构（部门，支持层级与预设负责人）
type Department struct {
	ID       uint   `gorm:"primaryKey" json:"id"`
	Name     string `gorm:"column:name" json:"name"`
	ParentID *uint  `gorm:"column:parent_id" json:"parentId"`
	Owners   string `gorm:"column:owners" json:"owners"` // 逗号分隔的负责人
	Sort     int    `gorm:"column:sort;default:0" json:"sort"`
}

func (Department) TableName() string { return "departments" }

// SystemSettings 系统设置（单行）：GitHub 仓库 + 代理（仅用于获取更新）
type SystemSettings struct {
	ID          uint   `gorm:"primaryKey;column:id" json:"-"`
	GithubRepo  string `gorm:"column:github_repo" json:"githubRepo"` // 形如 owner/repo
	GithubToken string `gorm:"column:github_token" json:"githubToken"`
	Proxy       string `gorm:"column:proxy" json:"proxy"`             // HTTP 代理，仅用于 GitHub 请求
	Port        int    `gorm:"column:port;default:18888" json:"port"` // 服务端监听端口
	// AllowedIPs IP 白名单（逗号分隔 CIDR），空 = 不限制
	// 例：198.18.188.0/23,127.0.0.1
	AllowedIPs string `gorm:"column:allowed_ips;size:500" json:"allowedIps"`
}

func (SystemSettings) TableName() string { return "system_settings" }

// ImportConflict 台账重复导入冲突（已确认资产不被覆盖，等人工选择按旧还是按新）
type ImportConflict struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	AssetID   uint      `gorm:"column:asset_id;index" json:"assetId"`
	IP        string    `gorm:"column:ip;index" json:"ip"`
	OldSystem string    `gorm:"column:old_system_name" json:"oldSystemName"`
	OldOwner  string    `gorm:"column:old_owner" json:"oldOwner"`
	OldDept   string    `gorm:"column:old_department" json:"oldDepartment"`
	NewSystem string    `gorm:"column:new_system_name" json:"newSystemName"`
	NewOwner  string    `gorm:"column:new_owner" json:"newOwner"`
	NewDept   string    `gorm:"column:new_department" json:"newDepartment"`
	CreatedAt time.Time `json:"createdAt"`
}

func (ImportConflict) TableName() string { return "import_conflicts" }
