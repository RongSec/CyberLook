package service

import (
	"log"
	"strings"

	"asset-platform/internal/config"
	"asset-platform/internal/model"
	"asset-platform/internal/target"
)

// PurgeExcludedData 把落进免扫描范围的存量数据删掉。
// 语义：既然这个范围"不要扫"，之前扫出来的东西也不该继续出现在资产/服务/队列里。
// 删除范围：services + assets（assets 级联删除页面快照与合规结果）+ host_states
// + task_units（队列单元：不摘掉的话节点每轮领到它 → 目标展开为空 → 三次失败被隔离成
// failed_unit，12-22 那 19 个「僵尸单元」就是这么来的）。
// **不删 scan_snapshots**——那是 IP 历史趋势的核心数据。
// 注意：同 IP 的多条归属记录一并删除（IP 都被排除了，归属也失去意义）。
func PurgeExcludedData(patterns []string) (assets int64, services int64) {
	if config.DB == nil || len(patterns) == 0 {
		return
	}
	ex := target.NewExcluder(patterns)

	ips := map[string]bool{}
	// 候选 IP 从所有可能残留的地方取：服务、资产、主机状态、任务队列单元。
	// 用 Raw 取文本形式的 IP：gorm 的 Pluck 会把 "ip::text" 当普通列名，拼出来的 SQL 非法
	var cand []string
	for _, sql := range []string{
		"SELECT DISTINCT host(ip) FROM services",
		"SELECT DISTINCT host(ip) FROM assets",
		"SELECT DISTINCT host(ip) FROM host_states",
		"SELECT DISTINCT ip::text FROM task_units",
	} {
		var part []string
		config.DB.Raw(sql).Scan(&part)
		cand = append(cand, part...)
	}
	for _, ip := range cand {
		if ip != "" && ip != "<nil>" && ex.Contains(ip) {
			ips[ip] = true
		}
	}
	if len(ips) == 0 {
		return
	}
	list := make([]string, 0, len(ips))
	for ip := range ips {
		list = append(list, ip)
	}
	r1 := config.DB.Where("ip IN ?", list).Delete(&model.Service{})
	r2 := config.DB.Where("ip IN ?", list).Delete(&model.Asset{})
	hs := config.DB.Where("ip IN ?", list).Delete(&model.HostState{})
	units := purgeTaskUnitsByIPs(list)
	if r1.Error != nil {
		log.Printf("[exclude] 删除服务失败: %v", r1.Error)
	}
	if r2.Error != nil {
		log.Printf("[exclude] 删除资产失败: %v", r2.Error)
	}
	log.Printf("[exclude] 排除范围清理：IP %d 个，服务 %d 条，资产 %d 条，主机状态 %d 条，队列单元 %d 个",
		len(list), r1.RowsAffected, r2.RowsAffected, hs.RowsAffected, units)
	return r2.RowsAffected, r1.RowsAffected
}

// PurgeExcludedTaskUnits 启动时按当前免扫清单校准一次队列：
// 把落在排除范围里的 IP 从 task_units / host_states 里摘掉（存量僵尸单元）。
// 幂等，只在有命中时写库；同时校准受影响任务的 error 摘要与 alive_count。
func PurgeExcludedTaskUnits() int64 {
	if config.DB == nil {
		return 0
	}
	patterns := ExcludeRangeStrings()
	if len(patterns) == 0 {
		return 0
	}
	ex := target.NewExcluder(patterns)
	var cand []string
	for _, sql := range []string{
		"SELECT DISTINCT ip::text FROM task_units",
		"SELECT DISTINCT host(ip) FROM host_states",
	} {
		var part []string
		config.DB.Raw(sql).Scan(&part)
		cand = append(cand, part...)
	}
	ips := map[string]bool{}
	for _, ip := range cand {
		if ip != "" && ip != "<nil>" && ex.Contains(ip) {
			ips[ip] = true
		}
	}
	if len(ips) == 0 {
		return 0
	}
	list := make([]string, 0, len(ips))
	for ip := range ips {
		list = append(list, ip)
	}
	hs := config.DB.Where("ip IN ?", list).Delete(&model.HostState{})
	units := purgeTaskUnitsByIPs(list)
	if units > 0 || hs.RowsAffected > 0 {
		log.Printf("[exclude] 启动校准：免扫清单命中 IP %d 个，移除队列单元 %d 个、主机状态 %d 条", len(list), units, hs.RowsAffected)
	}
	return units
}

// purgeTaskUnitsByIPs 把给定 IP 从所有任务的队列单元里摘掉，并校准受影响任务的摘要。
func purgeTaskUnitsByIPs(list []string) int64 {
	if len(list) == 0 {
		return 0
	}
	var taskIDs []uint
	config.DB.Model(&model.TaskUnit{}).Where("ip IN ?", list).Distinct("task_id").Pluck("task_id", &taskIDs)
	if len(taskIDs) == 0 {
		return 0
	}
	r := config.DB.Where("ip IN ?", list).Delete(&model.TaskUnit{})
	if r.Error != nil {
		log.Printf("[exclude] 摘除队列单元失败: %v", r.Error)
		return 0
	}
	if r.RowsAffected > 0 {
		for _, tid := range taskIDs {
			reconcileTaskAfterUnitPurge(tid)
		}
	}
	return r.RowsAffected
}

// reconcileTaskAfterUnitPurge 队列单元被摘掉后校准任务行：
//   - failed_unit 清零且 error 只剩隔离摘要 → 清掉 error（摘要已经不成立了）；
//   - 队列任务的 alive_count 跟着剩余单元数走（队列模式下它本来就等于单元数）。
func reconcileTaskAfterUnitPurge(taskID uint) {
	var task model.ScanTask
	if err := config.DB.First(&task, taskID).Error; err != nil {
		return
	}
	var total, failed int64
	config.DB.Model(&model.TaskUnit{}).Where("task_id = ?", taskID).Count(&total)
	config.DB.Model(&model.TaskUnit{}).Where("task_id = ? AND status = ?", taskID, model.UnitFailedUnit).Count(&failed)
	upd := map[string]interface{}{}
	if failed == 0 && task.Error != "" && strings.Contains(task.Error, "失败已隔离") {
		upd["error"] = ""
	}
	if task.QueueMode && int(total) != task.AliveCount {
		upd["alive_count"] = int(total)
	}
	if len(upd) > 0 {
		config.DB.Model(&model.ScanTask{}).Where("id = ?", taskID).Updates(upd)
	}
}
