package scanner

import "testing"

// TestSameSystemTitle 标题层的同义判定：同一套系统的中英/缩写/后缀写法必须判同。
// 背景（线上）：10.24.4.191 的 1043/1080/8443 端口，标题在中国名与英文名之间
// 来回翻，每条都被标成「新变更」；实际是同一套 UMC 统一管理控制台。
func TestSameSystemTitle(t *testing.T) {
	same := []struct{ a, b, why string }{
		{"统一管理控制台", "Unified Management Console", "中英互译"},
		{"UMC 统一管理控制台", "Unified Management Console", "缩写 + 中文"},
		{"UMC (Unified Management Console)", "统一管理控制台", "括号展开"},
		{"::联软IT安全运维管理系统::", "::Leagsoft security maintaining system::", "中英 + 装饰符"},
		{"联软IT安全运维管理系统", "联软IT安全运维管理系统 - 登录", "加登录后缀"},
		{"OpenSSH", "OpenSSH 8.9", "版本号后缀"},
		{"Mobi UMC 统一管理控制台", "统一管理控制台", "产品前缀"},
	}
	for _, c := range same {
		if !SameSystem(c.a, c.b, 0, 0) {
			t.Errorf("应判同一套系统（%s）：%q vs %q", c.why, c.a, c.b)
		}
	}

	diff := []struct{ a, b string }{
		{"nginx", "Apache Tomcat"},
		{"统一管理控制台", "统一身份认证平台"},
		{"会议系统", "Meeting System"}, // 业务名都丢了，不能靠 @system 自动合并
		{"OpenSSH", "Microsoft RDP"},
	}
	for _, c := range diff {
		if SameSystem(c.a, c.b, 0, 0) {
			t.Errorf("不应判同一套系统：%q vs %q", c.a, c.b)
		}
	}

	// 指纹优先：两侧都有指纹时以汉明距离为准，标题再像也不能推翻"页面变了"
	var fp uint64 = 0xFFFF_FFFF_FFFF_FFFF
	if SameSystem("统一管理控制台", "统一管理控制台", fp, 0) != true {
		t.Error("单侧指纹缺失时应退回标题判定")
	}
	if SameSystem("统一管理控制台", "统一管理控制台", fp, fp^0x1) != true {
		t.Error("指纹仅差 1 位应判同一页面")
	}
	if SameSystem("统一管理控制台", "统一管理控制台", fp, 0x0F0F_0F0F_0F0F_0F0F) == true {
		t.Error("指纹差异 32 位应判不同页面（页面确实变了）")
	}
}
