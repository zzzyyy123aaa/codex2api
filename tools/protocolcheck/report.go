package main

import (
	"fmt"
	"maps"
	"strings"
)

func escape(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ", "<", "&lt;", ">", "&gt;").Replace(s)
}

func outcome(r observation) string {
	verdict := "接受"
	if r.Rejected {
		verdict = "拒绝"
	}
	if len(r.Diagnostics) != 0 {
		verdict += " · " + strings.Join(r.Diagnostics, ", ")
	}
	return escape(verdict)
}

func summary(tc sample, r observation) string {
	if tc.Kind != "request" || len(r.Outputs) != 1 {
		return ""
	}
	return str(obj(parse(string(r.Outputs[0]))["reasoning"])["summary"])
}

func explain(tc sample, local, other observation) string {
	l, r := project(tc, local), project(tc, other)
	var fields []string
	switch {
	case local.Rejected && other.Rejected:
		return "均拒绝"
	case other.Rejected:
		return "对照端拒绝"
	case local.Rejected:
		if tc.Kind == "request" {
			fields = append(fields, "对照端放行")
			if strings.HasSuffix(tc.ID, "-parent") && r["parent"] == "" {
				fields = append(fields, "父引用消失")
			}
			if strings.HasSuffix(tc.ID, "-duplicate") {
				fields = append(fields, "重复键未拦截")
			}
			if strings.HasSuffix(tc.ID, "-aliases") {
				fields = append(fields, "上限="+r["limit"])
			}
			if v, ok := r["effort"]; ok {
				fields = append(fields, "推理档="+v)
			}
			if v, ok := r["parallel"]; ok {
				fields = append(fields, "parallel_tool_calls="+v)
			}
			if tc.ID == "r-verbosity" && len(other.Outputs) == 1 {
				o := parse(string(other.Outputs[0]))
				if o["verbosity"] == nil && obj(o["text"])["verbosity"] == nil {
					fields = append(fields, "未保留 verbosity")
				}
			}
			if strings.HasSuffix(tc.ID, "-orphan") || tc.ID == "r-id-reuse" {
				fields = append(fields, r["history"])
			}
		} else {
			fields = append(fields, "断流后对照端输出 "+r["terminals"]+" 个终态 "+r["finish"])
		}
	default:
		if !maps.Equal(l, r) {
			fields = append(fields, diff(l, r))
		}
		if a, b := summary(tc, local), summary(tc, other); a != b {
			fields = append(fields, "推理摘要 "+a+" → "+b)
		}
	}
	if len(fields) == 0 {
		return "一致"
	}
	return escape(strings.Join(fields, "，"))
}

func render(cases []sample, local, other []observation, hash string) string {
	var table strings.Builder
	same, refused, localReject, otherReject := 0, 0, 0, 0
	for i, tc := range cases {
		a, b := local[i], other[i]
		reason := explain(tc, a, b)
		if reason == "一致" {
			same++
		}
		if reason == "均拒绝" {
			refused++
		}
		if a.Rejected {
			localReject++
		}
		if b.Rejected {
			otherReject++
		}
		fmt.Fprintf(&table, "| `%s` | %s | %s | %s | %s |\n", tc.ID, outcome(a), outcome(b), reason, tc.note)
	}
	return fmt.Sprintf(`# B1 单跳协议对照结果

自建样本 %s，工具链 %s，New API [%s](https://github.com/QuantumNous/new-api/tree/%s)。输入清单 SHA-256 为 `+"`%s`"+`。

%d 组用例中，双方接受且抽查语义一致 %d 组，双方拒绝 %d 组，其他差异 %d 组。本地共拒绝 %d 组，对照端共拒绝 %d 组。本地以独立样本契约为准。任何一项不满足均会阻止更新此表。

编号 c 表示原始输入为 Chat，r 为 Responses。没有 json、sse 或 eof 标记的行是请求，其余为上游返回。差异方向为本地 → 对照端，∅ 表示缺项。usage 依次为输入、缓存、输出、推理、总量。只比较协议投影，原生证据仍按 A1–A4 独立判断。时间、自动分配的响应 ID 和对象键顺序不影响结论。

| 样本 | 本地 | RelayKit | 观察到的差异 | 本地约束 |
|---|---|---|---|---|
%s
`, fixtureVersion, toolchain, reference[:8], reference, hash, len(cases), same, refused, len(cases)-same-refused, localReject, otherReject, strings.TrimRight(table.String(), "\n"))
}
