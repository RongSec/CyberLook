package scanner

// 审计库单测：写入 / 读取 / 清理 / 禁用态 / 响应体截断。
// 通过 auditDBOverride 把库路径指到临时目录。

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openTestAudit 在临时目录建一个已初始化表结构的审计库 writer。
func openTestAudit(t *testing.T, project string) (*auditWriter, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "config.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(auditSchema); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return &auditWriter{db: db, project: project}, dbPath
}

func countRows(t *testing.T, dbPath, table, project string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	q := "SELECT COUNT(*) FROM " + table + " WHERE Project = ?"
	if err := db.QueryRow(q, project).Scan(&n); err != nil {
		t.Fatalf("查询 %s 失败: %v", table, err)
	}
	return n
}

func TestAuditWriteReadClear(t *testing.T) {
	w, dbPath := openTestAudit(t, "unit-audit")
	batch := []ScanResult{
		{IP: "10.0.0.1", Port: 22, Protocol: "SSH", Service: "ssh", Banner: "SSH-2.0-OpenSSH_8.9", Mid: "OpenSSH"},
		{IP: "10.0.0.2", Port: 80, Protocol: "HTTP", Service: "http", Title: "管理后台",
			StatusCode: "200", ContentLength: 123, Response: "<html>ok</html>", Fingerprint: "nginx"},
	}
	w.WriteBatch(batch)
	if w.failed != 0 {
		t.Fatalf("写入失败 %d 次", w.failed)
	}
	if w.written != 2 {
		t.Fatalf("written=%d 期望 2", w.written)
	}
	w.Close()

	if n := countRows(t, dbPath, "ipscan", "unit-audit"); n != 2 {
		t.Fatalf("ipscan 行数=%d 期望 2", n)
	}
	// 只有 HTTP 结果进 urlscan
	if n := countRows(t, dbPath, "urlscan", "unit-audit"); n != 1 {
		t.Fatalf("urlscan 行数=%d 期望 1", n)
	}

	// Host 列口径 = "ip:port"（与原 tscan 表一致，extractHost 可解析）
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var host string
	if err := db.QueryRow(`SELECT Host FROM urlscan WHERE Project='unit-audit'`).Scan(&host); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if host != "10.0.0.2:80" {
		t.Fatalf("Host=%s 期望 10.0.0.2:80", host)
	}
	if extractHost(host) != "10.0.0.2" {
		t.Fatalf("extractHost(%s) 应解析出纯 IP", host)
	}

	// ingest 完成后按 Project 清行（防占空间）
	if err := ClearAuditProject(dbPath, "unit-audit"); err != nil {
		t.Fatalf("清行失败: %v", err)
	}
	if n := countRows(t, dbPath, "ipscan", "unit-audit"); n != 0 {
		t.Fatalf("清理后 ipscan 仍 %d 行", n)
	}
	if n := countRows(t, dbPath, "urlscan", "unit-audit"); n != 0 {
		t.Fatalf("清理后 urlscan 仍 %d 行", n)
	}
}

func TestAuditDisabledWithoutEnable(t *testing.T) {
	// server/bench 进程不调 EnableAudit → 不建库（防中心容器磁盘无界增长）
	if AuditEnabled() {
		t.Skip("包内其他测试已 EnableAudit，跳过默认态断言")
	}
	if w := newAuditWriter("x", nil); w != nil {
		t.Fatal("未 EnableAudit 时不应创建 writer")
	}
}

func TestAuditResponseTruncatedAt200KB(t *testing.T) {
	w, dbPath := openTestAudit(t, "trunc")
	long := strings.Repeat("a", 201000)
	w.WriteBatch([]ScanResult{{IP: "1.1.1.1", Port: 80, Protocol: "HTTP", Service: "http", Response: long}})
	w.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT LENGTH(Response) FROM ipscan WHERE Project='trunc'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 200000 {
		t.Fatalf("响应体应截断到 200000，实际 %d", n)
	}
}

func TestAuditWriterNilSafe(t *testing.T) {
	var w *auditWriter
	w.WriteBatch([]ScanResult{{IP: "1.1.1.1", Port: 1}}) // 不 panic
	w.Close()
}

func TestEngineDBPathIsExeAdjacent(t *testing.T) {
	p := EngineDBPath()
	if filepath.Base(p) != "config.db" || filepath.Base(filepath.Dir(p)) != "config" {
		t.Fatalf("路径口径应为 <dir>/config/config.db，实际 %s", p)
	}
}

// TestPruneAuditProjects 会话型 Project 的过期清理：
// 在途会话保留、已结束会话删除、非队列 Project（人工 Default）不动。
func TestPruneAuditProjects(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(auditSchema); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	projects := []string{"agent-q-600-10.0.0.1", "agent-q-601-10.0.0.2", "Default", "weird"}
	for _, p := range projects {
		for _, tbl := range []string{"ipscan", "urlscan"} {
			if _, err := db.Exec("INSERT INTO "+tbl+" (Project, Host, Port) VALUES (?, ?, ?)", p, "10.0.0.1", "80"); err != nil {
				t.Fatalf("插入 %s 失败: %v", tbl, err)
			}
		}
	}
	db.Close()

	got := AuditProjectsIn(dbPath)
	if len(got) != len(projects) {
		t.Fatalf("AuditProjectsIn 期望 %d 个 Project，得到 %v", len(projects), got)
	}

	removed := PruneAuditProjectsIn(dbPath, "agent-q-", map[uint]bool{601: true})
	if len(removed) != 1 || removed[0] != "agent-q-600-10.0.0.1" {
		t.Fatalf("期望只清掉 600 会话，实际 removed=%v", removed)
	}
	if n := countRows(t, dbPath, "ipscan", "agent-q-601-10.0.0.2"); n != 1 {
		t.Fatalf("在途会话 601 的行不该被删，实际 %d", n)
	}
	if n := countRows(t, dbPath, "ipscan", "Default"); n != 1 {
		t.Fatalf("人工 Project 不该被删，实际 %d", n)
	}
	if n := countRows(t, dbPath, "urlscan", "agent-q-600-10.0.0.1"); n != 0 {
		t.Fatalf("过期会话的行应清空，实际 %d", n)
	}
	// 空 keep 集合 + 非法前缀：全部不动
	if r := PruneAuditProjectsIn(dbPath, "", map[uint]bool{}); r != nil {
		t.Fatalf("空前缀应直接返回 nil，实际 %v", r)
	}
	if n := countRows(t, dbPath, "ipscan", "weird"); n != 1 {
		t.Fatalf("形态不认识的 Project 不该被删，实际 %d", n)
	}
}

// TestPruneAuditByPolicyKeepsFresh 刚写完的数据不得被清理 ——
// 这条防的是真实事故：任务收敛 20 秒后审计行被判"陈旧"全删，节点「数据库管理」永远空。
func TestPruneAuditByPolicyKeepsFresh(t *testing.T) {
	w, dbPath := openTestAudit(t, "agent-q-750-10.0.0.1")
	w.WriteBatch([]ScanResult{{IP: "10.0.0.1", Port: 22, Protocol: "SSH"}})
	w.Close()

	removed, _ := PruneAuditByPolicy(dbPath, nil, 7*24*time.Hour, 0)
	if len(removed) != 0 {
		t.Fatalf("新鲜数据被删了: %v", removed)
	}
	if n := countRows(t, dbPath, "ipscan", "agent-q-750-10.0.0.1"); n != 1 {
		t.Fatalf("行数=%d 期望 1", n)
	}
}

// TestPruneAuditByPolicyDropsExpired 超过保留期的要删
// 直接 INSERT 带历史时间戳的行：走 writer 再 UPDATE 会踩 WAL 可见性，
// 测的就不是策略本身了（这段要验的是"过期判定 + 删除"）。
func TestPruneAuditByPolicyDropsExpired(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(auditSchema); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := db.Exec("INSERT INTO ipscan (Project,Host,Port,Protocol,CreatedAt) VALUES (?,?,?,?,?)",
		"agent-q-1-old", "10.0.0.9", "80", "HTTP", old); err != nil {
		t.Fatal(err)
	}
	db.Close()

	removed, _ := PruneAuditByPolicy(dbPath, nil, 7*24*time.Hour, 0)
	if len(removed) != 1 || removed[0] != "agent-q-1-old" {
		t.Fatalf("应删除过期 Project，得到 %v", removed)
	}
	if n := countRows(t, dbPath, "ipscan", "agent-q-1-old"); n != 0 {
		t.Fatalf("过期行未删净: %d", n)
	}
}

// TestPruneAuditByPolicyProtectsInFlight 在途会话即使超期也不删
func TestPruneAuditByPolicyProtectsInFlight(t *testing.T) {
	w, dbPath := openTestAudit(t, "agent-q-42-running")
	w.WriteBatch([]ScanResult{{IP: "10.0.0.5", Port: 443, Protocol: "HTTPS"}})
	w.Close()

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := db.Exec("UPDATE ipscan SET CreatedAt = ?", old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	removed, kept := PruneAuditByPolicy(dbPath, map[uint]bool{42: true}, 7*24*time.Hour, 0)
	if len(removed) != 0 {
		t.Fatalf("在途会话被删了: %v", removed)
	}
	if kept != 1 {
		t.Errorf("kept=%d 期望 1", kept)
	}
}

// TestEnsureAuditColumns 老库缺列时必须自动补齐。
// 现场症状：节点 config.db 的 ipscan 表是早期版本，没有 CreatedAt，
// CREATE TABLE IF NOT EXISTS 不补列，每条审计写入都报
// "table ipscan has no column named CreatedAt" 然后静默丢弃。
func TestEnsureAuditColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// 模拟早期表结构：只有前 4 列
	if _, err := db.Exec(`CREATE TABLE ipscan (Project TEXT, Host TEXT, Port TEXT, Protocol TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE urlscan (Project TEXT, Host TEXT, Port TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuditColumns(db); err != nil {
		t.Fatalf("补列失败: %v", err)
	}
	for table, want := range map[string][]string{
		"ipscan":  {"CreatedAt", "Response", "Lenbody"},
		"urlscan": {"CreatedAt", "Banner", "Protocol"},
	} {
		have := map[string]bool{}
		rows, err := db.Query("PRAGMA table_info(" + table + ")")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				t.Fatal(err)
			}
			have[strings.ToLower(name)] = true
		}
		rows.Close()
		for _, c := range want {
			if !have[strings.ToLower(c)] {
				t.Fatalf("%s 缺列 %s（补列未生效）", table, c)
			}
		}
	}
	// 补列后 INSERT 必须能走通（列顺序与 auditSchema 一致）
	if _, err := db.Exec(`INSERT INTO ipscan
		(Project,Host,Port,Protocol,Banner,Title,Os,Mid,StatusCode,Lenbody,Response,CreatedAt)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, "p", "1.1.1.1", "80", "tcp", "", "", "", "", "200", "1", "", "2026-11-30"); err != nil {
		t.Fatalf("补列后写入失败: %v", err)
	}
}
