package service

import (
	"log"
	"time"

	"asset-platform/internal/config"
	"asset-platform/internal/model"

	"gorm.io/gorm"
)

// StartTaskRun 任务开始时插入一条执行记录
func StartTaskRun(taskID uint) uint {
	now := time.Now()
	run := model.TaskRun{TaskID: taskID, Status: "running", StartedAt: &now}
	config.DB.Create(&run)
	// 每次执行重置「本轮即时入队」的 AI 识别计数（之前是进程内 map 只增不减，重跑不重置）
	ResetAIIdentifyCount(taskID)
	return run.ID
}

// FinishTaskRun 任务结束时回填本次执行的概览数据。
//
// 口径与任务概览（overview.go buildOverview）一致：只统计「本次执行」时间窗口
// [run.started_at, now] 内的数据。之前按 last_task_id / task_id 直接 count 得到的是
// 任务累计值——同一个任务重跑后「本次」数字越滚越大（12-22 那轮 appsFound 记了 20098，
// 实际本轮只扫到 17692）。
func FinishTaskRun(taskID uint, status string) {
	var run model.TaskRun
	if err := config.DB.Where("task_id = ? AND status = 'running'", taskID).
		Order("started_at DESC").First(&run).Error; err != nil {
		return
	}
	var t model.ScanTask
	_ = config.DB.First(&t, taskID).Error

	startAt := time.Time{}
	if run.StartedAt != nil {
		startAt = *run.StartedAt
	}
	if startAt.IsZero() {
		startAt = time.Now() // 没有开始时间就按空窗口处理，宁可为 0 也不回退成累计值
	}
	var appsFound, appsNew, vioTotal, vioNew int64
	config.DB.Model(&model.Service{}).Where("last_task_id = ? AND last_seen >= ?", taskID, startAt).Count(&appsFound)
	config.DB.Model(&model.Service{}).Where("task_id = ? AND first_seen >= ?", taskID, startAt).Count(&appsNew)
	config.DB.Model(&model.ComplianceResult{}).Where("last_task_id = ? AND last_seen >= ?", taskID, startAt).Count(&vioTotal)
	config.DB.Model(&model.ComplianceResult{}).Where("task_id = ? AND detected_at >= ?", taskID, startAt).Count(&vioNew)

	now := time.Now()
	dur := int(now.Sub(startAt).Seconds())
	if dur < 0 {
		dur = 0
	}
	config.DB.Model(&run).Updates(map[string]interface{}{
		"status": status, "finished_at": now, "duration_sec": dur,
		"total_ips": t.TotalIPs, "alive_ips": t.AliveCount,
		"apps_found": appsFound, "apps_new": appsNew,
		"violations": vioTotal, "violations_new": vioNew,
	})

	// 事件通知：本次执行发现的新资产 / 新违规（按次汇总，不逐条推送）
	if appsNew > 0 {
		NotifyNewAsset(taskID, t.Name, int(appsNew))
	}
	if vioNew > 0 {
		NotifyViolation(taskID, t.Name, int(vioNew))
	}
}

// CleanupStaleRuns 服务启动时把上一轮残留的 running 执行记录收尾，
// 否则崩溃后这些记录会永远显示「执行中」。
// 中断的轮次同样要补 duration_sec（之前只写 finished_at，时长一直显示 0）。
func CleanupStaleRuns() {
	now := time.Now()
	res := config.DB.Model(&model.TaskRun{}).
		Where("status = ?", "running").
		Updates(map[string]interface{}{
			"status":      "interrupted",
			"finished_at": now,
			"duration_sec": gorm.Expr(
				"CASE WHEN started_at IS NOT NULL THEN GREATEST(0, EXTRACT(EPOCH FROM (now() - started_at))::int) ELSE 0 END"),
		})
	if res.RowsAffected > 0 {
		log.Printf("[taskruns] 启动清理：将 %d 条残留 running 记录标记为 interrupted", res.RowsAffected)
	}
}
