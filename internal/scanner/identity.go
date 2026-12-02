package scanner

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"asset-platform/internal/similarity"
)

// 本文件负责「是不是同一套系统」的判定，供三处共用：
//   - 扫描入库（task.go）：决定标题是否合并、是否留下 prev_title
//   - AI 识别写回（aiident.go）：避免模型把中文名/英文名来回翻造成"新变更"
//   - 待处置分类（disposal.go）：决定 changed 标签
//
// 判定是**双重**的（用户口径）：
//  1. 页面指纹（SimHash）：两侧都有指纹时以指纹为准，汉明距离在阈值内 = 同一页面；
//  2. 标题语义：指纹缺失（历史数据 / 页面无正文）时退回标题判定，
//     要求能识别「同义的不同表述」——中英互译、缩写展开、加后缀、3-gram 接近。
//
// 两者都判不出来时才认为是变更。宁可少报，也不要每次扫描刷一屏假"新变更"。

// identitySynonym 中英同义概念词表：同一概念的两种写法归一成同一个标记。
//
// 只收"通用业务词"，不收产品名——产品名相同不代表同一套系统（两台机器都跑
// nginx 不是同一套系统），产品名不同也不代表不同系统（同一系统换了网关）。
var identitySynonym = map[string]string{
	"统一": "@unified", "unified": "@unified",
	"综合": "@unified", "integrated": "@unified",
	"管理": "@mgmt", "management": "@mgmt", "manage": "@mgmt", "manager": "@mgmt", "admin": "@mgmt",
	"控制台": "@console", "console": "@console",
	"系统": "@system", "system": "@system",
	"平台": "@platform", "platform": "@platform",
	"门户": "@portal", "portal": "@portal",
	"登录": "@login", "登陆": "@login", "login": "@login", "logon": "@login", "signin": "@login",
	"安全": "@security", "security": "@security",
	"监控": "@monitor", "monitor": "@monitor", "monitoring": "@monitor",
	"运维": "@ops", "operation": "@ops", "operations": "@ops",
	"maintenance": "@ops", "maintaining": "@ops", "maintain": "@ops",
	"管理后台": "@mgmt", "mgmt": "@mgmt", "administrator": "@mgmt",
	"数据": "@data", "data": "@data",
	"中心": "@center", "center": "@center", "centre": "@center",
	"服务": "@service", "service": "@service",
	"服务器": "@server", "server": "@server",
	"云": "@cloud", "cloud": "@cloud",
	"网络": "@network", "network": "@network",
	"设备": "@device", "device": "@device",
	"认证": "@auth", "authentication": "@auth", "authorization": "@auth", "授权": "@auth",
	"审计": "@audit", "audit": "@audit",
}

// identityNoise 与 merge.go 的 titleNoise 同源，但这里用于"概念骨架"比较，
// 只丢弃纯装饰词；会改变业务含义的词（统一/安全/数据…）已在词表里归一，不能丢。
var identityNoise = map[string]bool{
	"管理系统": true, "管理平台": true, "系统登录": true, "登录页": true, "登录界面": true,
	"管理后台": true, "后台管理": true, "管理中心": true,
	"升级版": true, "新版": true, "旧版": true, "版本": true,
	"网站": true, "官网": true, "后台": true, "首页": true, "主页": true,
	"欢迎": true, "the": true, "a": true, "of": true, "for": true,
}

// extractAcronyms 抽出标题里的纯 ASCII 缩写词（2~6 个字母、全大写），
// 并从标题中移除——"UMC 统一管理控制台" 与 "Unified Management Console"
// 靠缩写无法展开，但移除缩写后剩下的"统一管理控制台"能与英文名对齐。
func stripAcronyms(s string) string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r))
	})
	var keep []string
	for _, f := range fields {
		if isAcronym(f) {
			continue
		}
		keep = append(keep, f)
	}
	return strings.Join(keep, " ")
}

func isAcronym(w string) bool {
	if len(w) < 2 || len(w) > 6 {
		return false
	}
	for _, r := range w {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

// canonicalTitle 把标题压成"业务概念骨架"：
//
//	统一管理控制台        → @unified
//	Unified Management Console → @unified
//	UMC 统一管理控制台     → @unified
//	联软IT安全运维管理系统 → @security@ops
//
// 只保留词表命中的概念标记，其余词（产品名、机器名、装饰词）一律丢弃：
// 同一套系统在不同语言/不同扫描器下的差异，几乎都落在"概念之外"的部分。
func canonicalTitle(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	// HTML 实体与标点先归一，避免 &#x4E2D; 这类写法干扰
	s = normalizeForCompare(s) // 只保留字母数字与中文，且已小写
	if s == "" {
		return ""
	}
	// 中文按子串替换（无空格分词），英文按整词替换。normalizeForCompare 已经
	// 去掉了空格，混在一起会切不开，所以先处理中文、再按字符流处理英文词表。
	// 简化做法：对每个词表项，中文用直接替换；英文按"去掉空格后的整串"是否包含
	// 该词判断——对短标题足够，且不会误伤（词表都是常见业务词）。
	rest := s
	// 命中的概念先收集成集合，最后排序输出。
	// 不能按"匹配顺序"拼接：中文"统一管理控制台"与英文"Unified Management Console"
	// 命中的词长度不同，遍历顺序不同，拼出来会一个 @console@mgmt@unified、
	// 一个 @mgmt@unified@console——字符串不等，同义判定直接失效。
	toks := map[string]bool{}
	// 先按词表长度从长到短替换，避免"管理"吃掉"管理中心"
	for _, pair := range sortedSynonymPairs() {
		word, tok := pair[0], pair[1]
		if word == "" {
			continue
		}
		if strings.Contains(rest, word) {
			toks[tok] = true
			rest = strings.ReplaceAll(rest, word, "")
		}
	}
	if len(toks) == 0 {
		return ""
	}
	list := make([]string, 0, len(toks))
	for t := range toks {
		list = append(list, t)
	}
	sort.Strings(list)
	return strings.Join(list, "")
}

// sortedSynonymPairs 把词表按长度降序展开成 [word, token] 列表（长词优先匹配）。
func sortedSynonymPairs() [][2]string {
	type kv struct {
		w string
		t string
	}
	var list []kv
	for w, t := range identitySynonym {
		if identityNoise[w] {
			continue
		}
		list = append(list, kv{w, t})
	}
	// 长度降序（中文字符长度按 rune 算）
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && utf8.RuneCountInString(list[j].w) > utf8.RuneCountInString(list[j-1].w); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
	// 同一个标记可以有多条写法（login/logon/signin 全归 @login），全部保留：
	// 去重会丢掉"授权/authorization"这种长词，反而漏判。
	out := make([][2]string, 0, len(list))
	for _, it := range list {
		out = append(out, [2]string{it.w, it.t})
	}
	return out
}

// titlesEquivalent 标题层面是否表达同一件事。
//
// 顺序：严格相等 → 去噪归一相等 → 概念骨架相等（中英/缩写）→ 包含 → 3-gram。
func titlesEquivalent(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return a == b
	}
	if semanticEqual(a, b) {
		return true
	}
	if titleSimilar(a, b) { // 现有口径：去噪 + 包含 + 3-gram
		return true
	}
	ca, cb := canonicalTitle(a), canonicalTitle(b)
	// 概念骨架至少要两个概念词才下结论：只命中一个 @system / @platform 的标题
	// 说明业务名整个丢了（"会议系统" vs "Meeting System" 会都退化成 @system），
	// 这种宁可判"不同"，交给人看，也不要自动合并掉。
	if conceptCount(ca) >= 2 && ca == cb {
		return true
	}
	// 缩写剥离后再比一次：UMC 统一管理控制台 ↔ Unified Management Console
	if sa, sb := stripAcronyms(a), stripAcronyms(b); sa != a || sb != b {
		ca2, cb2 := canonicalTitle(sa), canonicalTitle(sb)
		if conceptCount(ca2) >= 2 && ca2 == cb2 {
			return true
		}
	}
	// 概念骨架包含关系（短的一侧至少两个概念，长短比例 ≥ 0.6）
	if conceptCount(ca) >= 2 && conceptCount(cb) >= 2 {
		short, long := ca, cb
		if len(short) > len(long) {
			short, long = long, short
		}
		if strings.Contains(long, short) &&
			float64(conceptCount(short))/float64(conceptCount(long)) >= 0.6 {
			return true
		}
	}
	return false
}

// conceptCount 概念骨架里有几个概念词（每个都以 @ 开头）。
func conceptCount(c string) int {
	return strings.Count(c, "@")
}

// SameSystem 双重判定：旧/新识别结果是不是同一套系统。
//
// 指纹优先：两侧都非 0 时以 SimHash 汉明距离为准（阈值见 similarity.DefaultThreshold），
// 页面没实质变化就是同一套系统——此时标题只是"同一页面的两种叫法"，不该算变更。
// 指纹缺失时退回标题语义判定。
func SameSystem(oldTitle, newTitle string, oldSim, newSim uint64) bool {
	if oldSim != 0 && newSim != 0 {
		return !similarity.Changed(oldSim, newSim, 0)
	}
	return titlesEquivalent(oldTitle, newTitle)
}

// MergeIdentificationWithSim 带页面指纹的标题合并。
//
// 与 MergeIdentification 的唯一差别：在"新旧都有值"的分支里，先用 SameSystem
// 做双重判定，判为同一套系统就直接沿用旧标题、不算变更。
// 这样「统一管理控制台 ↔ Unified Management Console」不会再被标成新变更，
// 标题也保持旧的（用户口径：同义表述沿用旧标题）。
func MergeIdentificationWithSim(old, new string, oldSim, newSim uint64) (string, string, bool) {
	old = strings.TrimSpace(old)
	new = strings.TrimSpace(new)
	if old == "" {
		if new != "" {
			return new, "fingerprint", true
		}
		return "", "", false
	}
	if new == "" {
		return old, "tscan", false
	}
	if isGenericTitle(old) && !isGenericTitle(new) {
		return new, "fingerprint", true
	}
	if isGenericTitle(old) && isGenericTitle(new) {
		return old, "tscan", false
	}
	if SameSystem(old, new, oldSim, newSim) {
		return old, "tscan", false
	}
	// 新值更模糊（旧值有产品名，新值只是 Management System / 登录页）：保留旧值。
	// 反过来"旧值是占位串、新值有名字"在调用方已按识别补全处理。
	if isGenericTitle(new) && !isGenericTitle(old) {
		return old, "tscan", false
	}
	return new, "tscan", true
}
