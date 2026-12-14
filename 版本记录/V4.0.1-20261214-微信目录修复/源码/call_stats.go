package main

import (
	"regexp"
	"sort"
	"strings"
)

var (
	callMessageRE = regexp.MustCompile(`(?s)<msg><!\[CDATA\[(.*?)\]\]></msg>`)
	callTimeRE    = regexp.MustCompile(`(?:(\d{1,3}):)?(\d{1,2}):(\d{2})`)
)

type callRecord struct {
	ChatID   string `json:"chat_id"`
	Chat     string `json:"chat"`
	TS       int64  `json:"ts"`
	IsSelf   bool   `json:"is_self"`
	Status   string `json:"status"`
	Seconds  int64  `json:"seconds"`
	HasTime  bool   `json:"has_time"`
	Before   int64  `json:"before_messages"`
	After    int64  `json:"after_messages"`
	BeforeMe int64  `json:"before_self_messages"`
	AfterMe  int64  `json:"after_self_messages"`
	BeforeCh int64  `json:"before_chars"`
	AfterCh  int64  `json:"after_chars"`
}

type callMonth struct {
	Month    string `json:"month"`
	Calls    int64  `json:"calls"`
	Answered int64  `json:"answered"`
	Missed   int64  `json:"missed"`
	Seconds  int64  `json:"seconds"`
}

type callDurationBin struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

type callContact struct {
	ChatID        string  `json:"chat_id"`
	Chat          string  `json:"chat"`
	Calls         int64   `json:"calls"`
	Answered      int64   `json:"answered"`
	Missed        int64   `json:"missed"`
	TotalSeconds  int64   `json:"total_seconds"`
	AverageSecond float64 `json:"average_seconds"`
}

type nearbyMessage struct {
	TS       int64
	IsSelf   bool
	TextSize int64
}

func parseCallEvent(content string) (status string, seconds int64, timed bool) {
	text := ""
	if match := callMessageRE.FindStringSubmatch(content); len(match) == 2 {
		text = strings.TrimSpace(match[1])
	}
	status = callStatus(text)
	if strings.Contains(text, "通话时长") {
		if match := callTimeRE.FindStringSubmatch(text); len(match) == 4 {
			return status, int64(atoi(match[1])*3600 + atoi(match[2])*60 + atoi(match[3])), true
		}
	}
	return status, 0, false
}

// CallStats analyzes call events without returning message bodies.
func (d *DB) CallStats(chat string, windowMinutes int) map[string]interface{} {
	d.mu.RLock()
	chat, err := d.resolveChatKeyLocked(chat)
	if err != nil {
		d.mu.RUnlock()
		return map[string]interface{}{"error": err.Error()}
	}
	rows, err := d.conn.Query("SELECT "+chatKeyExpr+", name, is_self, ts, content FROM msgs WHERE type='音视频通话' AND (?='' OR "+chatKeyExpr+"=?) ORDER BY ts, id", chat, chat)
	if err != nil {
		d.mu.RUnlock()
		return map[string]interface{}{"error": err.Error()}
	}
	calls := make([]callRecord, 0, 128)
	for rows.Next() {
		var key, name, content string
		var self int
		var ts int64
		if err := rows.Scan(&key, &name, &self, &ts, &content); err != nil {
			rows.Close()
			d.mu.RUnlock()
			return map[string]interface{}{"error": err.Error()}
		}
		status, seconds, timed := parseCallEvent(content)
		calls = append(calls, callRecord{ChatID: key, Chat: name, TS: ts, IsSelf: self == 1, Status: status, Seconds: seconds, HasTime: timed})
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		d.mu.RUnlock()
		return map[string]interface{}{"error": rowsErr.Error()}
	}
	nearbyByChat := map[string][]nearbyMessage{}
	query := "SELECT " + chatKeyExpr + ",ts,is_self,CASE WHEN type='文本' THEN content ELSE '' END FROM msgs WHERE type NOT IN ('音视频通话','系统消息','系统','撤回') AND ts>0 AND (?='' OR " + chatKeyExpr + "=?) ORDER BY " + chatKeyExpr + ",ts,id"
	nearRows, err := d.conn.Query(query, chat, chat)
	if err != nil {
		d.mu.RUnlock()
		return map[string]interface{}{"error": err.Error()}
	}
	for nearRows.Next() {
		var name string
		var msg nearbyMessage
		var content string
		var self int
		if err := nearRows.Scan(&name, &msg.TS, &self, &content); err != nil {
			nearRows.Close()
			d.mu.RUnlock()
			return map[string]interface{}{"error": err.Error()}
		}
		msg.IsSelf = self == 1
		msg.TextSize = int64(len([]rune(content)))
		nearbyByChat[name] = append(nearbyByChat[name], msg)
	}
	if err := nearRows.Err(); err != nil {
		nearRows.Close()
		d.mu.RUnlock()
		return map[string]interface{}{"error": err.Error()}
	}
	nearRows.Close()
	window := int64(windowMinutes) * 60
	for i := range calls {
		c := &calls[i]
		if c.TS <= 0 {
			continue
		}
		messages := nearbyByChat[c.ChatID]
		before := sort.Search(len(messages), func(i int) bool { return messages[i].TS >= c.TS-window })
		mid := sort.Search(len(messages), func(i int) bool { return messages[i].TS >= c.TS })
		after := sort.Search(len(messages), func(i int) bool { return messages[i].TS > c.TS+window })
		for _, msg := range messages[before:mid] {
			c.Before++
			if msg.IsSelf {
				c.BeforeMe++
			}
			c.BeforeCh += msg.TextSize
		}
		for _, msg := range messages[mid:after] {
			c.After++
			if msg.IsSelf {
				c.AfterMe++
			}
			c.AfterCh += msg.TextSize
		}
	}
	d.mu.RUnlock()

	statuses := map[string]int64{}
	hours, weekdays := make([]int64, 24), make([]int64, 7)
	monthsMap := map[string]*callMonth{}
	bins := []callDurationBin{{"不足 1 分钟", 0}, {"1–5 分钟", 0}, {"5–15 分钟", 0}, {"15–30 分钟", 0}, {"30–60 分钟", 0}, {"1–3 小时", 0}, {"3 小时以上", 0}}
	durations := make([]int64, 0, len(calls))
	var totalSeconds, missed, canceled, rejected, outgoing, incoming int64
	var beforeMessages, afterMessages, beforeChars, afterChars int64
	contactMap := map[string]*callContact{}
	for _, c := range calls {
		statuses[c.Status]++
		if c.IsSelf {
			outgoing++
		} else {
			incoming++
		}
		if c.Status == "未接/无应答" {
			missed++
		}
		if c.Status == "已取消" {
			canceled++
		}
		if c.Status == "已拒绝" {
			rejected++
		}
		contact := contactMap[c.ChatID]
		if contact == nil {
			contact = &callContact{ChatID: c.ChatID, Chat: c.Chat}
			contactMap[c.ChatID] = contact
		}
		contact.Chat = c.Chat
		contact.Calls++
		if c.Status == "未接/无应答" {
			contact.Missed++
		}
		beforeMessages += c.Before
		afterMessages += c.After
		beforeChars += c.BeforeCh
		afterChars += c.AfterCh
		if c.HasTime {
			totalSeconds += c.Seconds
			durations = append(durations, c.Seconds)
			contact.Answered++
			contact.TotalSeconds += c.Seconds
			switch {
			case c.Seconds < 60:
				bins[0].Count++
			case c.Seconds < 300:
				bins[1].Count++
			case c.Seconds < 900:
				bins[2].Count++
			case c.Seconds < 1800:
				bins[3].Count++
			case c.Seconds < 3600:
				bins[4].Count++
			case c.Seconds < 10800:
				bins[5].Count++
			default:
				bins[6].Count++
			}
		}
		t := timeUnix(c.TS)
		hours[t.Hour()]++
		weekdays[(int(t.Weekday())+6)%7]++
		key := t.Format("2006-01")
		if monthsMap[key] == nil {
			monthsMap[key] = &callMonth{Month: key}
		}
		monthsMap[key].Calls++
		if c.HasTime {
			monthsMap[key].Answered++
			monthsMap[key].Seconds += c.Seconds
		}
		if c.Status == "未接/无应答" {
			monthsMap[key].Missed++
		}
	}
	contacts := make([]callContact, 0, len(contactMap))
	for _, contact := range contactMap {
		if contact.Answered > 0 {
			contact.AverageSecond = float64(contact.TotalSeconds) / float64(contact.Answered)
		}
		contacts = append(contacts, *contact)
	}
	sort.Slice(contacts, func(i, j int) bool {
		if contacts[i].TotalSeconds != contacts[j].TotalSeconds {
			return contacts[i].TotalSeconds > contacts[j].TotalSeconds
		}
		return contacts[i].Calls > contacts[j].Calls
	})
	if len(contacts) > 50 {
		contacts = contacts[:50]
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	months := make([]callMonth, 0, len(monthsMap))
	for _, m := range monthsMap {
		months = append(months, *m)
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Month < months[j].Month })
	recent := calls
	if len(recent) > 100 {
		recent = recent[len(recent)-100:]
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	var average, median float64
	if len(durations) > 0 {
		average = float64(totalSeconds) / float64(len(durations))
		median = float64(durations[len(durations)/2])
		if len(durations)%2 == 0 {
			median = float64(durations[len(durations)/2-1]+durations[len(durations)/2]) / 2
		}
	}
	return map[string]interface{}{
		"chat": chat, "window_minutes": windowMinutes, "calls": len(calls), "outgoing": outgoing, "incoming": incoming,
		"answered": len(durations), "missed": missed, "canceled": canceled, "rejected": rejected,
		"other_status": statuses["其他"], "unknown_status": statuses["状态未知"], "statuses": statuses,
		"total_seconds": totalSeconds, "average_seconds": average, "median_seconds": median,
		"longest_seconds": func() int64 {
			if len(durations) == 0 {
				return 0
			}
			return durations[len(durations)-1]
		}(),
		"duration_bins": bins, "hours": hours, "weekdays": weekdays, "months": months,
		"contacts": contacts,
		"nearby":   map[string]int64{"before_messages": beforeMessages, "after_messages": afterMessages, "before_chars": beforeChars, "after_chars": afterChars},
		"recent":   recent,
	}
}

func callStatus(text string) string {
	switch {
	case strings.Contains(text, "无应答"), strings.Contains(text, "未接听"), strings.Contains(text, "未接"), strings.Contains(text, "无人接听"), strings.Contains(text, "未响应"):
		return "未接/无应答"
	case strings.Contains(text, "取消"):
		return "已取消"
	case strings.Contains(text, "拒绝"):
		return "已拒绝"
	case strings.Contains(text, "忙线"), strings.Contains(text, "正在通话"):
		return "忙线"
	case strings.Contains(text, "通话时长") && callTimeRE.MatchString(text):
		return "有时长记录"
	case strings.Contains(text, "通话中断"):
		return "通话中断"
	case strings.Contains(text, "其它设备接听"), strings.Contains(text, "其他设备接听"):
		return "其他设备接听"
	case text == "":
		return "状态未知"
	default:
		return "其他"
	}
}
