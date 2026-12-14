package main

import (
	"sort"
	"strings"
	"time"
)

// Stats 单会话统计（单次流式扫描 + 内存聚合，避免多次 GROUP BY 全表扫描）
func (d *DB) Stats(chat string, replyGapMinutes ...int) map[string]interface{} {
	d.mu.RLock()
	defer d.mu.RUnlock()
	chat, err := d.resolveChatKeyLocked(chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	rows, err := d.conn.Query("SELECT is_self, ts, type, content,minute_only FROM msgs WHERE "+chatKeyExpr+"=? ORDER BY ts, id", chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()

	var total, self, other int64
	var first, last int64
	typeCnt := map[string]int64{}
	hours := make([]int64, 24)
	week := make([]int64, 7)
	monthCnt := map[string]int64{}
	dailyMessages := map[string]*dayMessageCount{}
	var textCnt int64
	var lenSum int64
	emoCnt := map[string]int64{}
	selfLex, otherLex := newLexicon(), newLexicon()
	var bestDay string
	var bestDayCnt int64
	dayCnt := map[string]int64{}
	var latestNight string
	latestNightTS := int64(0)
	var selfTextChars, otherTextChars int64
	var selfMessages, otherMessages int64
	var selfTurns, otherTurns int64
	var selfStarts, otherStarts int64
	var bothSidesSessions int64
	var interactionSessions int64
	sessionHasSelf, sessionHasOther := false, false
	previousSender, previousSenderValid := 0, false
	var interactionLastTS int64
	activityDays := map[string]int{}
	var replies replyTiming
	if len(replyGapMinutes) > 0 {
		replies.gapSeconds = int64(replyGapMinutes[0]) * 60
	}

	for rows.Next() {
		var isSelf int
		var ts int64
		var typ, content string
		var minuteOnly bool
		if err := rows.Scan(&isSelf, &ts, &typ, &content, &minuteOnly); err != nil {
			return map[string]interface{}{"error": err.Error()}
		}
		replies.addTimed(isSelf, ts, typ, minuteOnly)
		total++
		if isSelf == 1 {
			self++
		} else {
			other++
		}
		if ts > 0 && (first == 0 || ts < first) {
			first = ts
		}
		if ts > last {
			last = ts
		}
		typeCnt[typ]++

		t := timeUnix(ts)
		h := t.Hour()
		hours[h]++
		week[(int(t.Weekday())+6)%7]++
		m := t.Format("2006-01")
		monthCnt[m]++

		day := t.Format("2006-01-02")
		dayCnt[day]++
		if ts > 0 {
			point := dailyMessages[day]
			if point == nil {
				point = &dayMessageCount{Date: day}
				dailyMessages[day] = point
			}
			point.Count++
			if isSelf == 1 {
				point.Self++
			} else {
				point.Other++
			}
		}
		if dayCnt[day] > bestDayCnt {
			bestDayCnt = dayCnt[day]
			bestDay = day
		}
		if (h >= 22 || h < 5) && ts > latestNightTS {
			latestNightTS = ts
			latestNight = t.Format("15:04")
		}

		if ts > 0 && (isSelf == 0 || isSelf == 1) && typ != "系统" && typ != "系统消息" && typ != "撤回" {
			if isSelf == 1 {
				selfMessages++
				activityDays[day] |= 1
			} else {
				otherMessages++
				activityDays[day] |= 2
			}
			newSession := interactionLastTS == 0 || ts-interactionLastTS >= 1800
			if newSession {
				if interactionSessions > 0 && sessionHasSelf && sessionHasOther {
					bothSidesSessions++
				}
				interactionSessions++
				sessionHasSelf, sessionHasOther = false, false
				previousSenderValid = false
				if isSelf == 1 {
					selfStarts++
				} else {
					otherStarts++
				}
			}
			interactionLastTS = ts
			if isSelf == 1 {
				sessionHasSelf = true
			} else {
				sessionHasOther = true
			}
			if !previousSenderValid || previousSender != isSelf {
				if isSelf == 1 {
					selfTurns++
				} else {
					otherTurns++
				}
			}
			previousSender, previousSenderValid = isSelf, true
		}

		if typ == "文本" {
			textCnt++
			chars := int64(len([]rune(content)))
			lenSum += chars
			// 表情
			if strings.HasPrefix(content, "[") {
				if i := strings.IndexByte(content, ']'); i > 0 && i <= 12 {
					emoCnt[content[:i+1]]++
				}
			}
			if isSelf == 1 {
				selfTextChars += chars
				selfLex.add(content)
			} else {
				otherTextChars += chars
				otherLex.add(content)
			}
		}
	}

	if err := rows.Err(); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	if interactionSessions > 0 && sessionHasSelf && sessionHasOther {
		bothSidesSessions++
	}
	type activityMonth struct {
		Month    string `json:"month"`
		Days     int    `json:"days"`
		BothDays int    `json:"both_days"`
	}
	activityByMonth := map[string]*activityMonth{}
	for day, sides := range activityDays {
		month := day[:7]
		if activityByMonth[month] == nil {
			activityByMonth[month] = &activityMonth{Month: month}
		}
		activityByMonth[month].Days++
		if sides == 3 {
			activityByMonth[month].BothDays++
		}
	}
	activity := make([]activityMonth, 0, len(activityByMonth))
	for _, month := range activityByMonth {
		activity = append(activity, *month)
	}
	sort.Slice(activity, func(i, j int) bool { return activity[i].Month < activity[j].Month })
	daily := make([]dayMessageCount, 0, len(dailyMessages))
	for _, point := range dailyMessages {
		daily = append(daily, *point)
	}
	sort.Slice(daily, func(i, j int) bool { return daily[i].Date < daily[j].Date })
	days := int64(0)
	if first > 0 && last > 0 {
		f, l := timeUnix(first), timeUnix(last)
		startDate := time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, time.UTC)
		endDate := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
		days = int64(endDate.Sub(startDate).Hours()/24) + 1
		if days < 1 {
			days = 1
		}
	}
	avgLen := 0.0
	if textCnt > 0 {
		avgLen = float64(lenSum) / float64(textCnt)
	}
	dailyAvg := 0.0
	if days > 0 {
		dailyAvg = float64(total) / float64(days)
	}

	// 月度序列覆盖会话实际记录跨度，由界面按需选择显示范围。
	type MonthPoint struct {
		Month string `json:"month"`
		Count int64  `json:"count"`
	}
	months := []MonthPoint{}
	if first > 0 && last > 0 {
		firstMonth := timeUnix(first)
		lastMonth := timeUnix(last)
		for month := time.Date(firstMonth.Year(), firstMonth.Month(), 1, 0, 0, 0, 0, firstMonth.Location()); !month.After(lastMonth); month = month.AddDate(0, 1, 0) {
			key := month.Format("2006-01")
			months = append(months, MonthPoint{key, monthCnt[key]})
		}
	}

	return map[string]interface{}{
		"chat":               chat,
		"total":              total,
		"self":               self,
		"other":              other,
		"first":              first,
		"last":               last,
		"active_days":        days,
		"actual_active_days": len(activityDays),
		"daily_avg":          round1(dailyAvg),
		"types":              typeCnt,
		"hours":              hours,
		"week":               week,
		"months":             months,
		"daily_messages":     daily,
		"sessions":           interactionSessions,
		"interaction": map[string]interface{}{
			"sessions": interactionSessions, "both_sides_sessions": bothSidesSessions,
			"self_starts": selfStarts, "other_starts": otherStarts,
			"self_turns": selfTurns, "other_turns": otherTurns,
			"self_messages": selfMessages, "other_messages": otherMessages,
			"self_text_chars": selfTextChars, "other_text_chars": otherTextChars,
			"activity": activity, "session_gap_seconds": 1800,
		},
		"reply_timing": replies.report(),
		"best_day":     bestDay,
		"best_day_cnt": bestDayCnt,
		"latest_night": latestNight,
		"avg_len":      round1(avgLen),
		"text_cnt":     textCnt,
		"self_words":   selfLex.words.pairs(40, 1),
		"other_words":  otherLex.words.pairs(40, 1),
		"vocabulary":   lexiconReport(selfLex, otherLex),
		"emojis":       topKV(emoCnt, 20),
	}
}

type dayMessageCount struct {
	Date  string `json:"date"`
	Count int64  `json:"count"`
	Self  int64  `json:"self"`
	Other int64  `json:"other"`
}

func addBigrams(freq map[string]int64, s string) {
	if strings.ContainsAny(s, "http<>{}[]\\/") {
		return
	}
	runes := []rune(s)
	if len(runes) > 80 {
		runes = runes[:80]
	}
	for i := 0; i+1 < len(runes); i++ {
		w := string(runes[i : i+2])
		if stopWords[w] {
			continue
		}
		freq[w]++
	}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n = n*10 + int(c-'0')
		}
	}
	return n
}

func median(a []int64) float64 {
	if len(a) == 0 {
		return 0
	}
	var s int64
	for _, v := range a {
		s += v
	}
	return float64(s) / float64(len(a))
}

func topKV(m map[string]int64, n int) [][2]interface{} {
	type kv struct {
		k string
		v int64
	}
	all := []kv{}
	for k, v := range m {
		all = append(all, kv{k, v})
	}
	// 简单排序（插入排序，n 通常<200）
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].v > all[j-1].v; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	out := [][2]interface{}{}
	for i := 0; i < len(all) && i < n; i++ {
		out = append(out, [2]interface{}{all[i].k, all[i].v})
	}
	return out
}
