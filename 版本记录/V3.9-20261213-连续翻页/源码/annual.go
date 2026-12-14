package main

import (
	"sort"
	"time"
	"unicode/utf8"
)

func (d *DB) AnnualYears(chat string) []int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	chat, err := d.resolveChatKeyLocked(chat)
	if err != nil {
		return []int{}
	}
	rows, err := d.conn.Query("SELECT ts FROM msgs WHERE "+chatKeyExpr+"=? AND ts>0 AND is_self IN (0,1) AND type NOT IN ('系统','系统消息','撤回')", chat)
	if err != nil {
		return []int{}
	}
	defer rows.Close()
	years := []int{}
	seen := map[int]bool{}
	for rows.Next() {
		var ts int64
		if rows.Scan(&ts) != nil {
			continue
		}
		year := timeUnix(ts).Year()
		if year >= 2000 && year <= 2100 && !seen[year] {
			seen[year] = true
			years = append(years, year)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	return years
}

type annualMonth struct {
	Month          string `json:"month"`
	Messages       int64  `json:"messages"`
	Self           int64  `json:"self"`
	Other          int64  `json:"other"`
	TextCharacters int64  `json:"text_characters"`
	ActiveDays     int64  `json:"active_days"`
}

type annualDay struct {
	Date     string `json:"date"`
	Messages int64  `json:"messages"`
	Self     int64  `json:"self"`
	Other    int64  `json:"other"`
}

// AnnualStats returns a two-person year-in-review using only the selected year.
func (d *DB) AnnualStats(chat string, year int, replyGapMinutes int) map[string]interface{} {
	if year < 2000 || year > 2100 {
		return map[string]interface{}{"error": "年份须为 2000 到 2100 之间"}
	}
	start := time.Date(year, 1, 1, 0, 0, 0, 0, time.Local).Unix()
	end := time.Date(year+1, 1, 1, 0, 0, 0, 0, time.Local).Unix()
	d.mu.RLock()
	chat, err := d.resolveChatKeyLocked(chat)
	if err != nil {
		d.mu.RUnlock()
		return map[string]interface{}{"error": err.Error()}
	}
	rows, err := d.conn.Query("SELECT is_self,ts,type,content,minute_only FROM msgs WHERE "+chatKeyExpr+"=? AND ts>=? AND ts<? ORDER BY ts,id", chat, start, end)
	if err != nil {
		d.mu.RUnlock()
		return map[string]interface{}{"error": err.Error()}
	}
	var total, self, other, textMessages, textChars int64
	var selfChars, otherChars, callRows, timedCalls, callSeconds, longestCall int64
	var first, last int64
	var bestDay string
	var bestDayCount int64
	var bestMonth string
	var bestMonthCount int64
	monthMap := map[string]*annualMonth{}
	dayMap := map[string]*annualDay{}
	hours, weekdays := make([]int64, 24), make([]int64, 7)
	var replies replyTiming
	replies.gapSeconds = int64(replyGapMinutes) * 60
	var previousSender int
	previousValid := false
	var startsSelf, startsOther, turnsSelf, turnsOther int64
	var lastInteraction int64
	var sessionSelf, sessionOther bool
	var sessions, bothSessions int64
	for rows.Next() {
		var sender int
		var ts int64
		var typ, content string
		var minuteOnly bool
		if err := rows.Scan(&sender, &ts, &typ, &content, &minuteOnly); err != nil {
			rows.Close()
			d.mu.RUnlock()
			return map[string]interface{}{"error": err.Error()}
		}
		if ts <= 0 {
			continue
		}
		replies.addTimed(sender, ts, typ, minuteOnly)
		if typ == "系统" || typ == "系统消息" || typ == "撤回" || (sender != 0 && sender != 1) {
			continue
		}
		total++
		if sender == 1 {
			self++
		} else {
			other++
		}
		t := timeUnix(ts)
		dayKey, monthKey := t.Format("2006-01-02"), t.Format("2006-01")
		day := dayMap[dayKey]
		if day == nil {
			day = &annualDay{Date: dayKey}
			dayMap[dayKey] = day
		}
		day.Messages++
		if sender == 1 {
			day.Self++
		} else {
			day.Other++
		}
		month := monthMap[monthKey]
		if month == nil {
			month = &annualMonth{Month: monthKey}
			monthMap[monthKey] = month
		}
		month.Messages++
		if sender == 1 {
			month.Self++
		} else {
			month.Other++
		}
		hours[t.Hour()]++
		weekdays[(int(t.Weekday())+6)%7]++
		if typ == "文本" && content != "" {
			textMessages++
			chars := int64(utf8.RuneCountInString(content))
			textChars += chars
			month.TextCharacters += chars
			if sender == 1 {
				selfChars += chars
			} else {
				otherChars += chars
			}
		}
		if typ == "音视频通话" {
			callRows++
			if _, s, timed := parseCallEvent(content); timed {
				timedCalls++
				callSeconds += s
				longestCall = max(longestCall, s)
			}
		}
		if first == 0 || ts < first {
			first = ts
		}
		if ts > last {
			last = ts
		}
		if day.Messages > bestDayCount || day.Messages == bestDayCount && dayKey < bestDay {
			bestDay, bestDayCount = dayKey, day.Messages
		}
		newSession := lastInteraction == 0 || ts-lastInteraction >= 1800
		if newSession {
			sessions++
			if sessionSelf && sessionOther {
				bothSessions++
			}
			sessionSelf, sessionOther = false, false
			previousValid = false
			if sender == 1 {
				startsSelf++
			} else {
				startsOther++
			}
		}
		lastInteraction = ts
		if sender == 1 {
			sessionSelf = true
		} else {
			sessionOther = true
		}
		if !previousValid || previousSender != sender {
			if sender == 1 {
				turnsSelf++
			} else {
				turnsOther++
			}
		}
		previousSender, previousValid = sender, true
	}
	rowsErr := rows.Err()
	rows.Close()
	d.mu.RUnlock()
	if rowsErr != nil {
		return map[string]interface{}{"error": rowsErr.Error()}
	}
	if sessionSelf && sessionOther {
		bothSessions++
	}
	for _, m := range monthMap {
		m.ActiveDays = 0
		if m.Messages > bestMonthCount || (m.Messages == bestMonthCount && m.Month < bestMonth) {
			bestMonth, bestMonthCount = m.Month, m.Messages
		}
	}
	days := make([]annualDay, 0, len(dayMap))
	for _, day := range dayMap {
		days = append(days, *day)
		if m := monthMap[day.Date[:7]]; m != nil {
			m.ActiveDays++
		}
	}
	months := make([]annualMonth, 0, len(monthMap))
	for _, m := range monthMap {
		months = append(months, *m)
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Month < months[j].Month })
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	longestStreak, streak := 0, 0
	previousDay := time.Time{}
	currentStreakStart := ""
	longestStreakStart, longestStreakEnd := "", ""
	for _, day := range days {
		current, _ := time.ParseInLocation("2006-01-02", day.Date, time.Local)
		if !previousDay.IsZero() && previousDay.AddDate(0, 0, 1).Equal(current) {
			streak++
		} else {
			streak = 1
			currentStreakStart = day.Date
		}
		if streak > longestStreak {
			longestStreak = streak
			longestStreakStart = currentStreakStart
			longestStreakEnd = day.Date
		}
		previousDay = current
	}
	averageChars := 0.0
	if textMessages > 0 {
		averageChars = float64(textChars) / float64(textMessages)
	}
	return map[string]interface{}{
		"chat": chat, "year": year, "total": total, "self": self, "other": other,
		"text_messages": textMessages, "text_characters": textChars, "average_text_characters": averageChars,
		"self_text_characters": selfChars, "other_text_characters": otherChars,
		"call_rows": callRows, "timed_calls": timedCalls, "call_seconds": callSeconds, "longest_call_seconds": longestCall,
		"active_days": len(days), "first": first, "last": last, "best_day": bestDay, "best_day_messages": bestDayCount,
		"best_month": bestMonth, "best_month_messages": bestMonthCount, "longest_streak": longestStreak,
		"longest_streak_start": longestStreakStart, "longest_streak_end": longestStreakEnd,
		"months": months, "days": days, "hours": hours, "weekdays": weekdays,
		"interaction":         map[string]int64{"sessions": sessions, "self_starts": startsSelf, "other_starts": startsOther, "self_turns": turnsSelf, "other_turns": turnsOther, "both_sides_sessions": bothSessions},
		"reply_timing":        replies.report(),
		"session_gap_minutes": 30,
	}
}
