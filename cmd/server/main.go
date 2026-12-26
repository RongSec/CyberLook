package main

import (
	"asset-platform/internal/model"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"asset-platform/internal/api"
	"asset-platform/internal/config"
	"asset-platform/internal/scanner"
	"asset-platform/internal/scheduler"
	"asset-platform/internal/service"
	"asset-platform/internal/version"

	"github.com/gin-gonic/gin"
)

func main() {
	// -version：打印版本/构建时间/提交号后退出。
	// 用途有二：发布流水线拉回镜像自检（确认推上去的确实是这一版），
	// 以及现场排障时确认"正在跑的到底是哪个镜像"。
	if len(os.Args) > 1 && (os.Args[1] == "-version" || os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Printf("cyberlook %s (build %s, commit %s)\n",
			version.Version, version.BuildTime, version.Commit)
		return
	}

	// 内网设备常用老式自签证书（负序列号），Go 1.23+ 默认在解析阶段就拒绝，
	// 连 InsecureSkipVerify 都绕不过去，导致 HTTPS 目标抓不到请求响应包。
	// 打开兼容开关后 TLS 握手能过，抓包/识别才可用。
	if os.Getenv("GODEBUG") == "" {
		_ = os.Setenv("GODEBUG", "x509negativeserial=1")
	} else if !strings.Contains(os.Getenv("GODEBUG"), "x509negativeserial") {
		_ = os.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509negativeserial=1")
	}
	cfg := config.Load()

	// 审计旁路落库：server 本机执行路径（nodeIds 为空 / 队列本机消费）同样落
	// 与 exe 同目录的 config/config.db（v0.0.27 D 项：此前只有 agent 进程启用，
	// 导致本机直跑任务的审计链缺失）。旁路语义不变：写失败只记日志、不影响扫描。
	scanner.EnableAudit()

	// 容器里 PID 1 是本进程，没有 init 负责回收孤儿：chromium 的 renderer 退出后
	// 会变 <defunct>，一轮压测累积 50+ 个。这里启用回收（仅 PID 1 生效），
	// 并用 scanner.CmdGuard 避免抢走 pg_dump/psql 的退出状态。
	scanner.StartChildReaper()

	// 识别链路审计（dry-run，不写业务表）：/app/asset-server audit-identify --unclear 100 --clear 30
	if len(os.Args) > 1 && os.Args[1] == "audit-identify" {
		runAuditIdentify(os.Args[2:])
		return
	}
	// 自研端口扫描 + 识别压测（替代 TscanPlus 的对拍工具）
	if len(os.Args) > 1 && os.Args[1] == "bench-scan" {
		runBenchScan(os.Args[2:])
		return
	}

	// 初始化数据库（失败仅告警，便于开发阶段先起服务）
	config.LatestAgentVersion = config.ComputeAgentVersion()
	log.Printf("[agent] 当前控制文件指纹: %s", config.LatestAgentVersion)

	if err := config.InitDB(cfg.PGDSN); err != nil {
		log.Printf("[warn] PostgreSQL 连接失败（服务仍会启动，DB 相关接口暂不可用）: %v", err)
	} else {
		config.RunMigrations("migrations")
		if err := service.InitDefaultUser(); err != nil {
			log.Printf("[warn] 默认用户初始化失败: %v", err)
		}
		service.CleanupStaleRuns()       // 收尾上一轮残留的执行记录
		service.StartFaultsCleanup()     // 每日清理过期故障记录（默认 30 天）
		service.CleanupOldFaults()       // 启动时先清一次
		service.CleanupOrphanPipelines() // 清理崩溃残留的孤儿断点
		service.PurgeDetachedUnits()     // 清掉没有任务行的队列单元（历史残留）
		service.PurgeExcludedTaskUnits() // 免扫清单里的 IP 不该留在队列里（存量僵尸单元：领到→展开为空→三次失败隔离）
		service.StartIdentityArbiter()   // 规则判不下来的变更，由模型兜底仲裁
		service.StartNodeReaper()        // 心跳超时节点置 offline（心跳恢复自动回 online）
		// 上一版每次渲染都新建 chromium profile，被 kill 时会留在 /tmp；启动时扫一遍
		if n, sz := scanner.CleanStaleChromeProfiles(); n > 0 {
			log.Printf("[browser] 清理 %d 个遗留 chromium 临时目录（%.1f MB）", n, float64(sz)/1048576)
		}
		// 只在「有运行中任务被中断」时才记录故障，正常启动/部署重启不是故障
		var runningCnt int64
		config.DB.Model(&model.ScanTask{}).Where("status = ?", "running").Count(&runningCnt)
		if runningCnt > 0 {
			service.RecordFault("server_restart", 0, "", 0,
				fmt.Sprintf("服务端重启，%d 个运行中任务被中断（已从断点恢复）", runningCnt))
		}
		// 断点续传：启动时把所有 running 任务的流水线恢复起来，
		// 会从 data/pipeline/<id>.json 读回 offset 与待下发池，继续探测/派发
		go func() {
			var running []model.ScanTask
			config.DB.Where("status = ?", "running").Find(&running)
			for _, t := range running {
				if t.QueueMode {
					// 队列任务恢复：节点侧领取循环自愈（agent 每轮轮询）；
					// 本机任务（node_ids 空）需要把进程内消费循环重新拉起来。
					if t.NodeIDs == "" {
						log.Printf("[恢复] 队列任务 #%d（%s）本机消费重启", t.ID, t.Name)
						go service.ExecuteTaskQueue(t.ID)
					}
					continue
				}
				log.Printf("[恢复] 任务 #%d（%s）运行中，从断点恢复流水线", t.ID, t.Name)
				service.DispatchNextBatch(t.ID)
			}
		}()
		// 每 30 秒巡检：节点离线/熔断时，把它名下未完成的分片收回重新派发
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for range t.C {
				if n := service.RescheduleOrphanShards(); n > 0 {
					log.Printf("[巡检] 收回 %d 个孤儿分片并重新派发", n)
				}
			}
		}()
		// IP 租约队列 reaper：租约过期回收（10s tick → 节点崩溃最迟 70s 单元回池）
		// + ETA 滚动采样 + 收敛巡检（v0.0.27）
		service.StartQueueReaper()
		scheduler.Start()
		// 分片停滞看门狗：节点还活着但扫描进程卡死（scanned 长时间不涨）时收尾或回收，
		// 否则分片永远 running，任务进度卡在 99%
		service.StartShardWatchdog()
		// 识别工作池随服务启动：库里 ai_need 的待办要能自己接着跑。
		// 之前只在"扫描入库"或"手动重识别"时启动，重启后整条队列静默停摆——
		// 表现为库里几百条 ai_need 一直不动、页面上看不到任何识别进度。
		service.StartAIWorkers()
	}

	r := gin.Default()

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "asset-platform"})
	})

	api.RegisterRoutes(r)

	// 静态文件服务（前端构建产物 web/dist 存在时，生产模式单端口部署）
	if _, err := os.Stat("web/dist/index.html"); err == nil {
		r.Static("/static", "web/dist/static")
		r.Static("/fonts", "web/dist/fonts") // 自托管字体（MiSans / 霞鹜文楷）
		for _, f := range []string{"favicon.ico", "favicon.svg", "logo-transparent.png", "logo-dark.png", "logo-256.png"} {
			if _, err := os.Stat("web/dist/" + f); err == nil {
				r.StaticFile("/"+f, "web/dist/"+f)
			}
		}
		r.StaticFile("/", "web/dist/index.html")
		r.NoRoute(func(c *gin.Context) {
			// 带扩展名的资源不存在时必须 404，
			// 否则会把 index.html 当作 css/js/woff2 返回（浏览器静默解析失败）
			if ext := path.Ext(c.Request.URL.Path); ext != "" && ext != ".html" {
				c.Status(http.StatusNotFound)
				return
			}
			c.File("web/dist/index.html") // SPA 回退
		})
		log.Printf("[asset-platform] 已启用前端静态服务 (web/dist)")
	}

	// 任务日志持久化：接到数据库（重启/换容器后日志还在）
	service.InitTaskLogStore()
	// 每日自动备份（pg_dump）+ 超期清理
	service.StartBackupScheduler()

	// 后台清理：每天清理 30 天前的扫描报告文件 + 7 天前的任务日志
	go func() {
		for {
			if n := service.CleanOldReports(30); n > 0 {
				log.Printf("[cleanup] 已清理过期扫描报告 %d 个", n)
			}
			if n := service.CleanOldTaskLogs(7); n > 0 {
				log.Printf("[cleanup] 已清理 7 天前的任务日志 %d 行", n)
			}
			time.Sleep(24 * time.Hour)
		}
	}()

	// 后台定期截图 + 定期清理快照（每 6 小时检查一次）
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		// 从数据库取最后一张快照的时间，避免服务重启后计时器重置导致永远不触发
		lastCapture := time.Now()
		if config.DB != nil {
			var last model.PageSnapshot
			if err := config.DB.Order("captured_at desc").First(&last).Error; err == nil && !last.CapturedAt.IsZero() {
				lastCapture = last.CapturedAt
			}
		}
		for range ticker.C {
			s := service.GetSnapshotSettings()
			if s.Enabled && time.Since(lastCapture) >= time.Duration(s.IntervalDays)*24*time.Hour {
				if ok, fail, err := service.CaptureWebServices(); err == nil {
					log.Printf("[snapshot] 定期截图完成：成功 %d，失败 %d", ok, fail)
				}
				lastCapture = time.Now()
			}
			if n := service.CleanOldSnapshots(s.RetentionDays); n > 0 {
				log.Printf("[snapshot] 清理过期快照 %d 个", n)
			}
		}
	}()

	// system_settings.port 优先于环境变量（系统配置页可改，改后需重启）
	if config.DB != nil {
		var ss model.SystemSettings
		if err := config.DB.First(&ss, 1).Error; err == nil && ss.Port > 0 {
			cfg.ServerPort = fmt.Sprint(ss.Port)
		}
	}
	addr := ":" + cfg.ServerPort
	log.Printf("[asset-platform] 服务启动于 %s", addr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second, // 防慢速请求堆积
		ReadTimeout:       0,                // SSE / 大文件上传需要长连接
		WriteTimeout:      0,                // SSE 长连接不能设写超时
		IdleTimeout:       120 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("服务启动失败: %v", err)
	}
}
