package config

import (
	"log"
	"time"

	"asset-platform/internal/agentver"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// DB 全局数据库连接
var DB *gorm.DB

// LatestAgentVersion 服务端期望的控制文件版本（来自 internal/agentver.Version）
//
// 它与平台版本号、与镜像构建时间**都无关**：只有 agent 行为真的变了才变。
// 历史教训：曾经用二进制 SHA256 做判据，agent 与 server 共享 internal 包，
// server 改一行代码重新构建，哈希就变，全集群节点被判定要升级，30 秒一轮
// 下载 11MB + 重启，扫描永远跑不完。
var LatestAgentVersion = agentver.Version

// AgentBinaryPath agent 二进制在容器内的路径（amd64，兼容历史命名）
const AgentBinaryPath = "/app/agent/scope-agent-linux"

// ComputeAgentVersion 默认架构（amd64）的控制文件版本。
func ComputeAgentVersion() string { return agentver.Version }

// AgentVersionFor 按架构返回控制文件版本。
//
// 保留 arch 参数是为了兼容既有调用点：版本标识已与架构解耦——同一个 agentver.Version
// 覆盖全部架构，五份控制文件副本的内容差异不再参与"是否需要升级"的判断。
func AgentVersionFor(arch string) string { return agentver.Version }

// InitDB 初始化 PostgreSQL 连接
func InitDB(dsn string) error {
	var err error
	DB, err = gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return err
	}
	// 连接池配置（防止 database is closed）
	sqlDB, err := DB.DB()
	if err == nil {
		sqlDB.SetMaxIdleConns(10)
		sqlDB.SetMaxOpenConns(100)
		sqlDB.SetConnMaxLifetime(time.Hour)
	}
	log.Printf("[db] PostgreSQL 连接成功")
	return nil
}
