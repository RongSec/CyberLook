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
// 标题之后再次变化会清空 verdict（task.go 扫描合并处 + aiident.go AI 写回处），
// 等待下一轮仲裁。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"asset-platform/internal/config"
	"asset-platform/internal/llm"
	"asset-platform/internal/model"
	"asset-platform/internal/scanner"
	"asset-platform/internal/similarity"
)

// arbiterBatch 每轮最多仲裁的条数：控制成本，跑不完下一轮继续。
const arbiterBatch = 8

// arbiterFailMax 同一服务连续仲裁失败几次后落 unclear 终态。
// 调用失败的记录不写 checked_at（下轮重试），但如果它一直失败会永久占住
// 待仲裁队列头部（每次取同一批），把后面的积压全卡死——所以连续失败到上限就
// 落 unclear 交给人工，和模型答"拿不准"的语义一致。
const arbiterFailMax = 2

var arbiterFails sync.Map // serviceID(uint) -> 连续失败次数(int)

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

// pendingIdentityRows 取一批待仲裁记录（规则判不同、模型还没给结论），
// 同时把规则就能结案的记录就地结案：
//   - 规则已判同（指纹/标题同义）→ 写 verdict=same（与模型仲裁 same 的处置一致）；
//   - 一侧是占位串（HTTP/404/localhost/默认页）→ 不调模型，只写 checked_at + note（verdict 留空）。
//
// 不结案的话它们永远排在最前面（Order last_seen DESC）被反复捞出又丢弃，
// 批次永远凑不出来 → 整个仲裁线程空转卡死：12-22 起 317 条待仲裁积压、
// identity_checked_at 停在 12-21 21:33 UTC 就是这个原因。
// 返回 (可交给模型的 rows, 本轮规则结案条数)。
func pendingIdentityRows() ([]model.Service, int) {
	var rows []model.Service
	config.DB.Where(
		`confirmed = ? AND confirmed_title <> '' AND title <> ''
		 AND confirmed_title <> title
		 AND (identity_verdict = '' OR identity_verdict IS NULL)
		 AND identity_checked_at IS NULL`, true).
		Order("last_seen DESC").Limit(arbiterBatch).Find(&rows)
	out := make([]model.Service, 0, len(rows))
	resolved := 0
	now := time.Now()
	for _, r := range rows {
		if scanner.SameSystem(r.ConfirmedTitle, r.Title, r.ConfirmedSimhash, r.PageSimhash) {
			// 规则已判同：直接结案成 same
			config.DB.Model(&model.Service{}).Where("id = ?", r.ID).Updates(map[string]interface{}{
				"identity_verdict":      "same",
				"identity_verdict_note": "规则判定同系统（未调用模型）",
				"identity_checked_at":   now,
			})
			resolved++
			continue
		}
		// 一侧是占位串（HTTP/404/localhost/默认页）的交给规则层：
		// 基线占位+新值有名字 = 识别补全（task.go 已自动换基线）；
		// 新值占位 = 沿用旧值。都不是"模型该裁"的问题。
		// 写 checked_at（verdict 留空）把它从待仲裁队列里摘掉；
		// 标题之后再变（task.go / aiident.go 清 verdict 时会连 checked_at 一起清）会重新入队。
		if scanner.GenericTitle(r.ConfirmedTitle) || scanner.GenericTitle(r.Title) {
			config.DB.Model(&model.Service{}).Where("id = ?", r.ID).Updates(map[string]interface{}{
				"identity_verdict_note": "占位标题，无需模型仲裁（规则层处置）",
				"identity_checked_at":   now,
			})
			resolved++
			continue
		}
		out = append(out, r)
	}
	return out, resolved
}

// runArbiterRound 仲裁一轮，返回处理条数（含规则就地结案）。
func runArbiterRound() int {
	if config.DB == nil {
		return 0
	}
	if len(llm.AvailableProfiles()) == 0 {
		return 0 // 没配 LLM：保持现状（留在待处置），不猜
	}
	rows, n := pendingIdentityRows()
	if len(rows) == 0 {
		return n
	}
	for i := range rows {
		svc := rows[i]
		verdict, note, err := arbitrateOne(&svc)
		now := time.Now()
		if err != nil {
			// 调用失败：不落 verdict，也不写 identity_checked_at（待仲裁查询要求
			// checked_at IS NULL，写了就再也不会重试），下一轮重试；只记 note 方便排查。
			// 连续失败到 arbiterFailMax 次 → 落 unclear 终态交给人工，避免死占队头。
			fv, _ := arbiterFails.LoadOrStore(svc.ID, 0)
			failN := fv.(int) + 1
			arbiterFails.Store(svc.ID, failN)
			if failN >= arbiterFailMax {
				arbiterFails.Delete(svc.ID)
				config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).Updates(map[string]interface{}{
					"identity_verdict":      "unclear",
					"identity_verdict_note": truncateStr(fmt.Sprintf("仲裁连续失败 %d 次: %v", failN, err), 200),
					"identity_checked_at":   now,
				})
				n++
				log.Printf("[identity] #%d %s:%d 仲裁连续失败 %d 次，落 unclear 交人工（%v）", svc.ID, svc.IP, svc.Port, failN, err)
			} else {
				config.DB.Model(&model.Service{}).Where("id = ?", svc.ID).
					Update("identity_verdict_note", truncateStr("仲裁失败: "+err.Error(), 200))
			}
			continue
		}
		arbiterFails.Delete(svc.ID)
		up := map[string]interface{}{
			"identity_checked_at":   now,
			"identity_verdict":      verdict,
			"identity_verdict_note": truncateStr(note, 200),
		}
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
