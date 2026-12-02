package service

// identityarbiter 「同系统判定」的模型兜底仲裁（用户口径：规则判不下来时，
// 由模型拿着足够的信息做最终判定）。
//
// 处理对象：已确认端口、基线标题 ≠ 当前标题、且**规则层**（SameSystem：
// 页面指纹 + 标题同义）判不出"同一套系统"的记录。
//
// 仲裁结论写回 services.identity_verdict：
//   same    → 标题沿用基线（用户口径：同义表述沿用旧标题），prev_title 清空，
//             待处置页不再出现这条"新变更"；
//   diff    → 留在待处置，等人工核对；
//   unclear → 同上，不猜。
//
// 标题之后再次变化会清空 verdict（见 task.go 合并处），等待下一轮仲裁。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"asset-platform/internal/config"
	"asset-platform/internal/llm"
	"asset-platform/internal/model"
	"asset-platform/internal/scanner"
	"asset-platform/internal/similarity"
)

// arbiterBatch 每轮最多仲裁的条数：控制成本，跑不完下一轮继续。
const arbiterBatch = 8

// StartIdentityArbiter 启动仲裁循环（服务端启动时 goroutine 调一次）。
func StartIdentityArbiter() {
	go func() {
		// 启动后等 90s：避开迁移高峰和首轮扫描写库高峰
		time.Sleep(90 * time.Second)
		for {
			n := runArbiterRound()
			if n == 0 {
				time.Sleep(3 * time.Minute)
			} else {
				// 有活干就紧凑一点，把积压清完
				time.Sleep(10 * time.Second)
			}
		}
	}()
	log.Printf("[identity] 模型仲裁线程已启动（规则判不下来的变更由模型兜底）")
}

// pendingIdentityRows 取一批待仲裁记录（规则判不同、模型还没给结论）。
func pendingIdentityRows() []model.Service {
	var rows []model.Service
	config.DB.Where(
		`confirmed = ? AND confirmed_title <> '' AND title <> ''
		 AND confirmed_title <> title
		 AND (identity_verdict = '' OR identity_verdict IS NULL)`, true).
		Order("last_seen DESC").Limit(arbiterBatch).Find(&rows)
	// 规则已经判同的（历史遗留 verdict 空）不需要仲裁
	out := rows[:0]
	for _, r := range rows {
		if scanner.SameSystem(r.ConfirmedTitle, r.Title, r.ConfirmedSimhash, r.PageSimhash) {
			continue // 规则已判同
		}
		// 一侧是占位串（HTTP/404/localhost/默认页）的交给规则层：
		// 基线占位+新值有名字 = 识别补全（task.go 已自动换基线）；
		// 新值占位 = 沿用旧值。都不是"模型该裁"的问题。
		if scanner.GenericTitle(r.ConfirmedTitle) || scanner.GenericTitle(r.Title) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// runArbiterRound 仲裁一轮，返回处理条数。
func runArbiterRound() int {
	if config.DB == nil {
		return 0
	}
	if len(llm.AvailableProfiles()) == 0 {
		return 0 // 没配 LLM：保持现状（留在待处置），不猜
	}
	rows := pendingIdentityRows()
	if len(rows) == 0 {
		return 0
	}
	n := 0
	for i := range rows {
		svc := rows[i]
		verdict, note, err := arbitrateOne(&svc)
		now := time.Now()
		up := map[string]interface{}{"identity_checked_at": now}
		if err != nil {
			// 调用失败：不落 verdict，下一轮重试；但记 note 方便排查
			up["identity_verdict_note"] = truncateStr("仲裁失败: "+err.Error(), 200)
			config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).Updates(up)
			continue
		}
		up["identity_verdict"] = verdict
		up["identity_verdict_note"] = truncateStr(note, 200)
		switch verdict {
		case "same":
			if scanner.GenericTitle(svc.ConfirmedTitle) && !scanner.GenericTitle(svc.Title) {
				// 基线是占位串、新值是真名字：把基线换成真名字（识别补全），
				// 不能把真名字退回 404/默认页标题
				up["confirmed_title"] = svc.Title
				up["confirmed_simhash"] = svc.PageSimhash
			} else {
				// 沿用旧标题（用户口径：同义表述沿用旧的），prev_title 清掉
				up["title"] = svc.ConfirmedTitle
				up["prev_title"] = ""
			}
		}
		config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).Updates(up)
		n++
		log.Printf("[identity] #%d %s:%d 仲裁=%s（%s）", svc.ID, svc.IP, svc.Port, verdict, note)
	}
	return n
}

// arbitrateOne 组装证据调用模型，解析结论。
func arbitrateOne(svc *model.Service) (verdict, note string, err error) {
	dist := -1
	if svc.ConfirmedSimhash != 0 && svc.PageSimhash != 0 {
		dist = similarity.Hamming(svc.ConfirmedSimhash, svc.PageSimhash)
	}
	simDesc := "不可用（任一侧为 0，老数据未算过指纹）"
	if dist >= 0 {
		simDesc = fmt.Sprintf("汉明距离 %d（≤16 视为页面未变，>16 视为页面大改）", dist)
	}

	prompt := fmt.Sprintf(`你在资产测绘平台里做「同系统判定」：一个端口前后两次识别出的名字，是否指同一套业务系统。误判的代价是把同一套系统标成"新变更"打扰运维，或者把真变更放过去，两者都要避免。

【证据】
- 端口：%s:%d（服务类型 %s）
- 基线名字（上次人工确认）：%s
- 本次识别名字：%s
- 页面内容指纹：%s
- HTTP 状态码：基线 %s → 本次 %s
- 页面长度：基线 %d → 本次 %d
- 技术栈指纹：基线 %s → 本次 %s

【判定口径】
1. 同一套系统、只是叫法不同（中英文互译、缩写展开、品牌词前后缀、加"系统/平台/管理/登录/控制台"这类通用词、版本号差异）→ same
2. 页面内容指纹显示页面没变 → same
3. 业务系统确实不同（不同厂商产品、不同业务领域、页面整体换掉）→ diff
4. 证据不足、拿不准 → unclear（宁可 unclear，不要硬猜）

只输出 JSON，不要多余文字：
{"verdict":"same|diff|unclear","reason":"不超过40字的理由"}`,
		svc.IP, svc.Port, svc.Service,
		orNone(svc.ConfirmedTitle), orNone(svc.Title),
		simDesc,
		orNone(svc.PrevStatusCode), orNone(svc.StatusCode),
		svc.PrevContentLength, svc.ContentLength,
		orNone(svc.PrevFingerprint), orNone(svc.Fingerprint),
	)

	req := llm.ChatRequest{
		Model: "", // 空则由池按 profile 决定
		Messages: []llm.Message{
			{Role: "user", Content: prompt},
		},
		MaxTokens: 200,
	}
	if req.Model == "" {
		// ChatRequest.Model 为空时 callOne 会透传空 model，部分网关会 400：
		// 取第一个可用 profile 的模型名兜底。
		if ps := llm.AvailableProfiles(); len(ps) > 0 {
			req.Model = ps[0].Model
		}
	}

	// 110s：与 aiident 的预算一致。网关开思考时单条 20~90 秒，60s 会大面积超时
	// （实测 3 连超时），宁可慢也不能整轮空转。
	res, err := chatWithCtxTimeout(context.Background(), req, 110*time.Second)
	if err != nil {
		return "", "", err
	}
	answer := ""
	if res.Resp != nil && len(res.Resp.Choices) > 0 {
		answer = res.Resp.Choices[0].Message.Content
	}
	var v struct {
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	}
	if e := json.Unmarshal([]byte(extractJSON(answer)), &v); e != nil || v.Verdict == "" {
		return "", "", fmt.Errorf("模型输出无法解析: %s", truncateStr(answer, 120))
	}
	switch strings.ToLower(v.Verdict) {
	case "same":
		return "same", v.Reason, nil
	case "diff":
		return "diff", v.Reason, nil
	default:
		return "unclear", v.Reason, nil
	}
}
