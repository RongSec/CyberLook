package service

import (
	"log"
	"time"

	"asset-platform/internal/config"
	"asset-platform/internal/model"
	"asset-platform/internal/scanner"
	"asset-platform/internal/target"
)

// 活跃 / 睡眠 结算
//
// 口径（与用户确认过的规则一致）：
//   * 计数单位是「这个 IP 被完整扫描的轮次」，不是任务条数。
//     - 只有真正扫过的 IP 才计数：队列模式下只取 status=done 的单元，
//       领取失败/隔离的 IP 不算一轮（否则会把没扫到的 IP 判成缺席）。
//     - 「一轮」= task_runs 的一行（task_runs.id），不是 task_id：定时任务会反复重跑，
//       同一个任务每重跑一轮都该算新的一轮。之前幂等键用 task_id，首轮把
//       host_states.last_task_id 写成任务 ID 后，后续所有重跑的收尾结算全被跳过
//       （活跃/睡眠从 12-01 起冻结）。
//     - 同一次执行重复收尾（并发重入）仍然是幂等的：last_run_id == 本 run 就直接跳过。
//     - 本轮扫到过哪些端口，按 services.last_task_id=本任务 且 last_seen >= 本轮 started_at 判定。
//   * 主机存活（本轮扫到至少一个开放端口）：
//       - 扫到的端口 → active，缺席计数清零
//       - 没扫到的端口 → 缺席 +1，连续 3 轮 → sleeping
//   * 主机不存活（本轮一个端口都没扫到）：
//       - 主机缺席 +1，连续 3 轮 → 该 IP 旗下所有服务 sleeping
//       - 期间任何一次重新扫到 → 立即回 active
//   * 不做旁路存活探测（ICMP-only 主机不参与）：核心监控对象是服务不是主机，
//     一个端口都不开的主机等价于没有服务，按睡眠处理即可，不值得为它加 probe 链路。
//   * 任何情况下都不删除服务记录：只改 activity，避免"删了行，下轮重扫又变成新发现"。
const activitySleepThreshold = 3

// latestRunOfTask 返回任务最近一次执行记录（task_runs 一行 = 一轮）；查不到返回 nil。
func latestRunOfTask(taskID uint) *model.TaskRun {
	var run model.TaskRun
	if err := config.DB.Where("task_id = ?", taskID).
		Order("started_at DESC, id DESC").Limit(1).Find(&run).Error; err != nil || run.ID == 0 {
		return nil
	}
	return &run
}

// SettleActivity 本机扫描完成后结算活跃/睡眠
func SettleActivity(taskID uint, targetIPs []string, results []scanner.ScanResult) {
	alivePorts := map[string]map[int]bool{}
	for _, r := range results {
		if alivePorts[r.IP] == nil {
			alivePorts[r.IP] = map[int]bool{}
		}
		alivePorts[r.IP][r.Port] = true
	}
	var runID uint
	if run := latestRunOfTask(taskID); run != nil {
		runID = run.ID
	}
	settle(runID, taskID, targetIPs, alivePorts)
}

// SettleActivityForTask 队列/节点模式：按任务已入库的结果结算。
// 只统计「真正扫完」的单元（status=done）：领取失败/隔离的 IP 没被扫过，不能算缺席一轮。
// 判定依据是 services.last_task_id = 本任务 且 last_seen 落在本轮窗口内（该端口本轮被扫到过）。
func SettleActivityForTask(taskID uint) {
	if config.DB == nil || taskID == 0 {
		return
	}
	var runID uint
	var since *time.Time
	if run := latestRunOfTask(taskID); run != nil {
		runID = run.ID
		since = run.StartedAt
	}
	var ips []string
	config.DB.Model(&model.TaskUnit{}).
		Where("task_id = ? AND status = ?", taskID, "done").
		Distinct("ip").Pluck("ip", &ips)

	// 没有单元表（单机直扫、未走队列）才回退到任务 IP 段。
	// 注意必须先看「有没有 unit」，而不是「有没有 done 的 unit」：
	// 全部领取失败时 done 为空，回退到整段 IP 会把根本没扫到的 IP 判成缺席一轮。
	var unitCount int64
	config.DB.Model(&model.TaskUnit{}).Where("task_id = ?", taskID).Count(&unitCount)
	if unitCount == 0 {
		var task model.ScanTask
		if err := config.DB.First(&task, taskID).Error; err == nil {
			ips = target.Resolve(parseTargets(task.IPRanges), ExcludeRangeStrings())
		}
	}
	alivePorts := map[string]map[int]bool{}
	type row struct {
		IP   string
		Port int
	}
	var rows []row
	// 注意必须用 host(ip) 而不是 ip::text：真实库 services.ip 是 inet，
	// inet::text 会带上 /32 掩码（"10.0.0.10/32"），和 task_units 里的
	// "10.0.0.10" 永远对不上 → 本轮扫到的端口全被当成「没扫到」，
	// 每轮结算都把正常主机判失联、服务 miss_count 一路涨到睡眠
	// （单测库 AutoMigrate 出来是 text 列，所以这类问题只在真库复验时暴露）。
	q := config.DB.Model(&model.Service{}).Select("host(ip) AS ip, port").
		Where("last_task_id = ?", taskID)
	if since != nil {
		// 只认本轮扫到的：老数据 last_task_id 也是本任务，但 last_seen 是上几轮的
		q = q.Where("last_seen >= ?", *since)
	}
	if err := q.Scan(&rows).Error; err != nil {
		log.Printf("[活跃度] 任务 #%d 结算查询本轮存活端口失败：%v", taskID, err)
	}
	for _, r := range rows {
		if alivePorts[r.IP] == nil {
			alivePorts[r.IP] = map[int]bool{}
		}
		alivePorts[r.IP][r.Port] = true
	}
	settle(runID, taskID, ips, alivePorts)
}

// settle 结算主体：alivePorts = 本次扫到的 ip → 端口集合。
// roundKey 是幂等键：本轮 task_runs.id；查不到执行记录（历史数据/直扫）时退回 taskID。
func settle(runID uint, taskID uint, targetIPs []string, alivePorts map[string]map[int]bool) {
	if config.DB == nil || len(targetIPs) == 0 {
		return
	}
	roundKey := int64(runID)
	if runID == 0 {
		roundKey = int64(taskID)
	}

	woke, slept, hostSlept := 0, 0, 0
	for _, ip := range targetIPs {
		var hs model.HostState
		hasHost := config.DB.Where("ip = ?", ip).First(&hs).Error == nil
		if hasHost && hs.LastRunID == roundKey {
			continue // 这一轮已经结算过（幂等：同一次执行重复收尾不双计；重跑是新 run，会重新结算）
		}
		ports := alivePorts[ip]

		if len(ports) > 0 {
			upsertHostState(ip, true, 0, taskID, roundKey)
			var svcs []model.Service
			config.DB.Where("ip = ?", ip).Find(&svcs)
			for _, s := range svcs {
				if ports[s.Port] {
					if s.Activity != model.ActivityActive || s.MissCount != 0 {
						config.DB.Model(&model.Service{}).Where("id = ?", s.ID).
							Updates(map[string]interface{}{"activity": model.ActivityActive, "miss_count": 0})
						woke++
					}
					continue
				}
				if s.LastMissRun == roundKey {
					continue
				}
				miss := s.MissCount + 1
				act := s.Activity
				if miss >= activitySleepThreshold {
					act = model.ActivitySleeping
				}
				config.DB.Model(&model.Service{}).Where("id = ?", s.ID).Updates(map[string]interface{}{
					"miss_count": miss, "activity": act,
					"last_miss_task": taskID, "last_miss_run_id": roundKey,
				})
				if act == model.ActivitySleeping && s.Activity != model.ActivitySleeping {
					slept++
				}
			}
			continue
		}

		// 主机不存活：缺席累积，达到阈值把旗下全部服务标睡眠
		miss := 1
		if hasHost {
			miss = hs.MissCount + 1
		}
		upsertHostState(ip, false, miss, taskID, roundKey)
		if miss >= activitySleepThreshold {
			r := config.DB.Model(&model.Service{}).Where("ip = ? AND activity <> ?", ip, model.ActivitySleeping).
				Update("activity", model.ActivitySleeping)
			if r.Error == nil && r.RowsAffected > 0 {
				hostSlept++
				slept += int(r.RowsAffected)
			}
		}
	}

	if woke+slept > 0 {
		log.Printf("[活跃度] 任务 #%d（run #%d）结算：唤醒 %d 条，睡眠 %d 条（主机整体睡眠 %d 台）", taskID, runID, woke, slept, hostSlept)
	}
}

// upsertHostState 写入主机状态（同一 IP 一行）
func upsertHostState(ip string, alive bool, miss int, taskID uint, roundKey int64) {
	config.DB.Exec(`
		INSERT INTO host_states (ip, alive, miss_count, last_task_id, last_run_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (ip) DO UPDATE SET
			alive = EXCLUDED.alive,
			miss_count = EXCLUDED.miss_count,
			last_task_id = EXCLUDED.last_task_id,
			last_run_id = EXCLUDED.last_run_id,
			updated_at = EXCLUDED.updated_at`,
		ip, alive, miss, taskID, roundKey, time.Now())
}

// WakeServices 外部让某 IP 的服务立即回到活跃（人工确认处置时用）
func WakeServices(ip string) {
	if config.DB == nil {
		return
	}
	config.DB.Model(&model.Service{}).Where("ip = ?", ip).
		Updates(map[string]interface{}{"activity": model.ActivityActive, "miss_count": 0})
	upsertHostState(ip, true, 0, 0, 0)
}
