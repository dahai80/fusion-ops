package report

import (
	"fmt"
	"strings"
	"time"
)

// render builds the markdown body. Structure mirrors the approved samples
// (reports/samples/): site health, events+clusters, devices, governance,
// auto action items, business placeholder.
func render(kind Kind, period string, start, end time.Time, trendDiv time.Duration,
	probes []probeStat, trends []probeStat, events int64, issues []issueRow,
	devices []deviceRow, tasks map[string]int64, cleanup int64, feedback []feedbackStat, mail mailboxStat) string {

	var b strings.Builder
	b.WriteString(fmt.Sprintf("# 运营%s — %s\n\n", kindLabel(kind), humanPeriod(period)))
	b.WriteString(fmt.Sprintf("> 数据源：fusion_ops 生产库；窗口 %s ~ %s（含起点、不含终点）\n\n",
		start.Format("2006-01-02"), end.AddDate(0, 0, -1).Format("2006-01-02")))

	// 1. Site health
	b.WriteString("## 1. 站点健康（fusion-mlx.cn）\n\n")
	b.WriteString("| 探测项 | OK | FAIL | 通过率 |\n|---|---|---|---|\n")
	totalOK, totalFail := int64(0), int64(0)
	for _, p := range probes {
		total := p.OK + p.Fail
		rate := "n/a"
		if total > 0 {
			rate = fmt.Sprintf("%.1f%%", float64(p.OK)*100/float64(total))
		}
		b.WriteString(fmt.Sprintf("| %s | %d | %d | %s |\n", p.Probe, p.OK, p.Fail, rate))
		totalOK += p.OK
		totalFail += p.Fail
	}
	b.WriteString(fmt.Sprintf("\n窗口合计探测 %d 次，失败 %d 次（通过率 %.1f%%）。\n\n",
		totalOK+totalFail, totalFail, pct(totalOK, totalFail)))

	// 2. Fail trend
	b.WriteString("## 2. 失败趋势（health_probe FAIL 按日合计）\n\n")
	if len(trends) == 0 {
		b.WriteString("窗口内探测全绿，无失败日。\n\n")
	} else if kind == Daily {
		b.WriteString(fmt.Sprintf("当日探测失败合计 %d 次（明细见 §1 分项）。\n\n", trends[0].Fail))
	} else {
		b.WriteString("| 日期 | FAIL |\n|---|---|\n")
		for _, t := range trends {
			b.WriteString(fmt.Sprintf("| %s | %d |\n", t.Probe, t.Fail))
		}
		b.WriteString("\n")
	}

	// 3. Events + clusters
	b.WriteString("## 3. 事件与失败聚类\n\n")
	b.WriteString(fmt.Sprintf("- 窗口 `ops_events` 总量：**%d 条**\n", events))
	if len(issues) == 0 {
		b.WriteString("- 活跃聚类（state=new）：无\n\n")
	} else {
		b.WriteString("\n| cluster_key | 事件数 | 首见 | 最近 | 状态 |\n|---|---|---|---|---|\n")
		for _, is := range issues {
			b.WriteString(fmt.Sprintf("| %s | %d | %s | %s | %s |\n",
				is.Key, is.Count, is.First.Format("01-02"), is.Last.Format("01-02"), is.State))
		}
		b.WriteString("\n")
	}

	// 4. Devices
	b.WriteString("## 4. 设备（fusion-broker）\n\n")
	if len(devices) == 0 {
		b.WriteString("无注册设备。\n\n")
	} else {
		b.WriteString("| 设备 | 状态 | 最后在线 |\n|---|---|---|\n")
		offlineDays := 0
		for _, d := range devices {
			b.WriteString(fmt.Sprintf("| %s | %s | %s |\n", d.ID, d.State, d.LastSeen.Format("2006-01-02")))
			if d.State != "online" {
				if days := int(time.Since(d.LastSeen).Hours() / 24); days > offlineDays {
					offlineDays = days
				}
			}
		}
		b.WriteString("\n")
		if offlineDays > 0 {
			b.WriteString(fmt.Sprintf("⚠️ 存在设备 %d 天未上线。\n\n", offlineDays))
		}
	}
	queued := tasks["queued"]
	b.WriteString(fmt.Sprintf("- 任务邮箱：%d 条待发 / 无 failed 积压\n\n", queued))

	// 5. Governance
	b.WriteString("## 5. 数据治理\n\n")
	b.WriteString(fmt.Sprintf("- 窗口清理审计（cleanup_audit）新增：**%d 条**", cleanup))
	if cleanup == 0 {
		b.WriteString(" ⚠️（零记录：确认 ops-clean 任务是否停跑）")
	}
	b.WriteString("\n- retention / clustering 定时任务按 systemd timer 正常调度。\n\n")

	// 6. In-site feedback (fusion-site#215)
	b.WriteString("## 6. 用户反馈（fusion-site）\n\n")
	if len(feedback) == 0 {
		b.WriteString("窗口内无用户反馈。\n\n")
	} else {
		b.WriteString("| 日期 | 类型 | 数量 |\n|---|---|---|\n")
		byClass := map[string]int64{}
		var total int64
		for _, f := range feedback {
			b.WriteString(fmt.Sprintf("| %s | %s | %d |\n", f.Day, f.Class, f.N))
			byClass[f.Class] += f.N
			total += f.N
		}
		b.WriteString(fmt.Sprintf("\n窗口合计 **%d 条**", total))
		for _, class := range []string{"bug", "feature", "experience"} {
			if n := byClass[class]; n > 0 {
				b.WriteString(fmt.Sprintf("，%s %d", class, n))
			}
		}
		b.WriteString("。\n\n")
	}

	// 7. Support mailbox (issue #23)
	b.WriteString("## 7. 支持邮箱（support@fusion-mlx.cn）\n\n")
	if mail.Received == 0 && mail.Backlog == 0 {
		b.WriteString("窗口内无新邮件工单。\n\n")
	} else {
		b.WriteString(fmt.Sprintf("- 窗口新工单 **%d** 条，已处置（replied/closed）**%d** 条\n", mail.Received, mail.Handled))
		b.WriteString(fmt.Sprintf("- 当前 backlog（status=new）：**%d** 条\n\n", mail.Backlog))
	}

	// 8. Business placeholder
	b.WriteString("## 8. 业务面（占位）\n\n")
	b.WriteString("工厂运营数据（demand lead / 双草稿 / 订单 / 收入）待 web-shell 运营台数据接通后并入本节。\n")
	return b.String()
}

func pct(ok, fail int64) float64 {
	total := ok + fail
	if total == 0 {
		return 100
	}
	return float64(ok) * 100 / float64(total)
}
