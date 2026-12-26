package service

// 活跃/睡眠结算口径单测（需要 Postgres，同 TEST_PG_URL 约定）。
//
// 运行：TEST_PG_URL=postgres://asset:asset123@127.0.0.1:5432/ledger_test?sslmode=disable \
//       go test ./internal/service/ -run TestSettleActivity -v
//
// 锁定三条口径：
//  1. 计数单位是「该 IP 被完整扫描一轮」：一轮 = task_runs 一行。
//     同一个定时任务重跑（新的 run）每一轮都要计数——旧版幂等键用 task_id，
//     首轮之后所有重跑都被跳过，活跃/睡眠冻结。
//     同一次执行的重复收尾才是幂等（不双计）。
//  2. 领取失败/隔离的单元（status=failed_unit）不算一轮 —— 没扫到不等于没服务。
//  3. 一个端口都没开的主机按缺席累积，连续 3 轮 → 旗下服务睡眠；再现即回活跃。
//     且「本轮扫到」看 services.last_seen 落在本轮 started_at 之后（老数据 last_task_id 相同也不算）。

import (
	"os"
	"testing"
	"time"

	"asset-platform/internal/config"
	"asset-platform/internal/model"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupActivityDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("TEST_PG_URL")
	if dsn == "" {
		t.Skip("TEST_PG_URL 未设置，跳过活跃度结算测试（需要 Postgres）")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	config.DB = db
	if err := db.AutoMigrate(&model.Asset{}, &model.Service{}, &model.HostState{},
		&model.TaskUnit{}, &model.ScanTask{}, &model.TaskRun{}); err != nil {
		t.Fatalf("AutoMigrate 失败: %v", err)
	}
	db.Exec("TRUNCATE assets, services, host_states, task_units, scan_tasks, task_runs RESTART IDENTITY")
	// 真实库 services.ip / host_states.ip 是 inet（迁移 002 改的），AutoMigrate 建出来却是 text。
	// 两种列对 ::text 行为不同：inet::text 会带 /32 掩码（"10.99.0.2/32"），按文本精确比较会永远失配。
	// 这里显式改回 inet，保证结算类测试跑在和生产一致的类型上（防「text 列下测试全绿、真库全错」）。
	if err := db.Exec("ALTER TABLE services ALTER COLUMN ip TYPE inet USING ip::inet").Error; err != nil {
		t.Fatalf("services.ip 改 inet 失败: %v", err)
	}
	if err := db.Exec("ALTER TABLE host_states ALTER COLUMN ip TYPE inet USING ip::inet").Error; err != nil {
		t.Fatalf("host_states.ip 改 inet 失败: %v", err)
	}
}

func newTask(t *testing.T, name string) model.ScanTask {
	t.Helper()
	task := model.ScanTask{Name: name, IPRanges: "10.99.0.2", Status: "running"}
	if err := config.DB.Create(&task).Error; err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	return task
}

// newRun 给任务追加一轮执行记录（task_runs 一行）。
func newRun(t *testing.T, taskID uint, started time.Time) model.TaskRun {
	t.Helper()
	run := model.TaskRun{TaskID: taskID, Status: "running", StartedAt: &started}
	if err := config.DB.Create(&run).Error; err != nil {
		t.Fatalf("建执行记录失败: %v", err)
	}
	return run
}

func TestSettleActivityRounds(t *testing.T) {
	setupActivityDB(t)

	const ip = "10.99.0.2"
	asset := model.Asset{IP: ip, Source: "scan", Status: "confirmed"}
	config.DB.Create(&asset)
	svc := model.Service{
		AssetID: &asset.ID, IP: ip, Port: 80, Protocol: "HTTP",
		Activity: model.ActivityActive, MissCount: 0,
	}
	config.DB.Create(&svc)

	base := time.Now().Add(-time.Hour) // 本轮窗口的起点（远早于测试写入的 last_seen）

	// --- 第 1 个任务：单元被隔离（没扫过），不能算缺席一轮 ---
	t1 := newTask(t, "failed-unit")
	newRun(t, t1.ID, base)
	config.DB.Create(&model.TaskUnit{TaskID: t1.ID, IP: ip, Status: "failed_unit"})
	SettleActivityForTask(t1.ID)
	var got model.Service
	var hs model.HostState
	config.DB.First(&got, svc.ID)
	if got.MissCount != 0 {
		t.Fatalf("领取失败的单元不该计入缺席，实际 miss_count=%d", got.MissCount)
	}
	if config.DB.Where("ip = ?", ip).First(&hs).Error == nil && hs.MissCount != 0 {
		t.Fatalf("领取失败的单元不该写主机缺席，实际 %d", hs.MissCount)
	}

	// --- 第 2 个任务：扫完但一个端口都没开 → 主机缺席 +1（端口级计数不动）---
	// 主机级缺席由 host_states 承载：主机整体失联时不需要给每个端口单独计数，
	// 达到阈值一次性把旗下服务标睡眠。
	t2 := newTask(t, "rounds")
	config.DB.Create(&model.TaskUnit{TaskID: t2.ID, IP: ip, Status: "done"})
	r1 := newRun(t, t2.ID, base)
	SettleActivityForTask(t2.ID)
	config.DB.First(&got, svc.ID)
	config.DB.Where("ip = ?", ip).First(&hs)
	if hs.MissCount != 1 || hs.Alive {
		t.Fatalf("第 1 轮主机缺席应为 1，实际 miss=%d alive=%v", hs.MissCount, hs.Alive)
	}
	if got.Activity != model.ActivityActive {
		t.Fatalf("第 1 轮还不该睡眠，实际 %s", got.Activity)
	}
	if hs.LastRunID != int64(r1.ID) {
		t.Fatalf("host_states.last_run_id 应记本轮 run id=%d，实际 %d", r1.ID, hs.LastRunID)
	}

	// 同一次执行重复收尾（幂等）：同一个 run 不再加 1
	SettleActivityForTask(t2.ID)
	config.DB.Where("ip = ?", ip).First(&hs)
	if hs.MissCount != 1 {
		t.Fatalf("同一 run 重复结算不应双计，实际 miss=%d", hs.MissCount)
	}

	// --- 同一个任务继续重跑（新 run）缺席累计 → 第 3 轮睡眠 ---
	// 这正是旧版冻结的场景：task_id 没变，但每一轮都是新的 run，必须继续计数。
	newRun(t, t2.ID, base.Add(time.Minute))
	SettleActivityForTask(t2.ID)
	config.DB.First(&got, svc.ID)
	config.DB.Where("ip = ?", ip).First(&hs)
	if hs.MissCount != 2 || got.Activity != model.ActivityActive {
		t.Fatalf("同任务第 2 轮：host miss 应为 2 且仍活跃，实际 miss=%d activity=%s", hs.MissCount, got.Activity)
	}
	newRun(t, t2.ID, base.Add(2*time.Minute))
	SettleActivityForTask(t2.ID)
	config.DB.First(&got, svc.ID)
	config.DB.Where("ip = ?", ip).First(&hs)
	if hs.MissCount != 3 || got.Activity != model.ActivitySleeping {
		t.Fatalf("同任务连续 3 轮缺席应睡眠，实际 host miss=%d activity=%s", hs.MissCount, got.Activity)
	}

	// --- 第 4 轮扫到该端口 → 立即回活跃，计数清零 ---
	// 判定「本轮扫到」必须同时满足 last_task_id=任务ID 且 last_seen 晚于本轮 started_at。
	newRun(t, t2.ID, base.Add(3*time.Minute))
	config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).
		Updates(map[string]interface{}{"last_task_id": t2.ID, "last_seen": base.Add(3 * time.Minute)})
	SettleActivityForTask(t2.ID)
	config.DB.First(&got, svc.ID)
	config.DB.Where("ip = ?", ip).First(&hs)
	if got.MissCount != 0 || got.Activity != model.ActivityActive {
		t.Fatalf("重新扫到应回活跃并清零，实际 miss=%d activity=%s", got.MissCount, got.Activity)
	}
	if !hs.Alive || hs.MissCount != 0 {
		t.Fatalf("重新扫到主机应回存活，实际 alive=%v miss=%d", hs.Alive, hs.MissCount)
	}

	// --- 第 5 轮：last_task_id 仍是本任务，但 last_seen 是上一轮的（早于本轮 started_at）---
	// 老数据都挂在同一个 last_task_id 下，不能拿它当「本轮扫到」的证据。
	newRun(t, t2.ID, base.Add(4*time.Minute))
	SettleActivityForTask(t2.ID)
	config.DB.First(&got, svc.ID)
	config.DB.Where("ip = ?", ip).First(&hs)
	if hs.Alive || hs.MissCount != 1 {
		t.Fatalf("本轮没扫到应只认 last_seen 窗口：alive=%v miss=%d", hs.Alive, hs.MissCount)
	}
	if got.Activity != model.ActivityActive || got.MissCount != 0 {
		t.Fatalf("主机整体缺席走 host_states 计数，端口级计数不动：activity=%s miss=%d", got.Activity, got.MissCount)
	}
}