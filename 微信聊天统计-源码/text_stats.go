package main

import (
	"sort"
	"strings"
	"unicode/utf8"
)

type textSide struct {
	lengths, turns []int
	chars, long    int
}

func textMedian(values []int) interface{} {
	if len(values) == 0 {
		return nil
	}
	sort.Ints(values)
	n := len(values)
	if n%2 == 1 {
		return float64(values[n/2])
	}
	return float64(values[n/2-1]+values[n/2]) / 2
}

func (s *textSide) report() map[string]interface{} {
	bins := make([]int, 6)
	for _, n := range s.lengths {
		i := sort.SearchInts([]int{5, 20, 50, 100, 300}, n)
		bins[i]++
	}
	var avg, turnAvg interface{}
	if len(s.lengths) > 0 {
		avg = float64(s.chars) / float64(len(s.lengths))
	}
	if len(s.turns) > 0 {
		turnAvg = float64(s.chars) / float64(len(s.turns))
	}
	return map[string]interface{}{"messages": len(s.lengths), "characters": s.chars, "mean": avg, "median": textMedian(s.lengths), "turns": len(s.turns), "turn_mean": turnAvg, "turn_median": textMedian(s.turns), "long_messages": s.long, "bins": bins}
}

type textMonth struct {
	Month string `json:"month"`
	Self  int    `json:"self"`
	Other int    `json:"other"`
}

type textDay struct {
	Date  string `json:"date"`
	Self  int    `json:"self"`
	Other int    `json:"other"`
}

type textAnalysis struct {
	self, other    textSide
	previousTS     int64
	previousSender int
	hasPrevious    bool
	turnChars      int
	turnHasText    bool
	first, last    int64
	months         map[string]*textMonth
	days           map[string]*textDay
}

func (a *textAnalysis) flush() {
	if !a.turnHasText {
		return
	}
	s := &a.other
	if a.previousSender == 1 {
		s = &a.self
	}
	s.turns = append(s.turns, a.turnChars)
	a.turnChars, a.turnHasText = 0, false
}

func (a *textAnalysis) add(sender int, ts int64, typ, content string, threshold int) {
	if ts <= 0 || (sender != 0 && sender != 1) || typ == "系统" || typ == "系统消息" || typ == "撤回" {
		return
	}
	if a.hasPrevious && (sender != a.previousSender || ts-a.previousTS >= 1800) {
		a.flush()
	}
	a.previousTS, a.previousSender, a.hasPrevious = ts, sender, true
	if typ != "文本" {
		return
	}
	n := utf8.RuneCountInString(content)
	if n == 0 {
		return
	}
	if a.first == 0 {
		a.first = ts
	}
	a.last = ts
	s := &a.other
	if sender == 1 {
		s = &a.self
	}
	s.lengths = append(s.lengths, n)
	s.chars += n
	if n > threshold {
		s.long++
	}
	a.turnChars += n
	a.turnHasText = true
	if a.months == nil {
		a.months = map[string]*textMonth{}
	}
	m := timeUnix(ts).Format("2006-01")
	if a.months[m] == nil {
		a.months[m] = &textMonth{Month: m}
	}
	date := timeUnix(ts).Format("2006-01-02")
	if a.days == nil {
		a.days = map[string]*textDay{}
	}
	if a.days[date] == nil {
		a.days[date] = &textDay{Date: date}
	}
	if sender == 1 {
		a.months[m].Self += n
		a.days[date].Self += n
	} else {
		a.months[m].Other += n
		a.days[date].Other += n
	}
}

func (a *textAnalysis) report(name string, threshold int) map[string]interface{} {
	a.flush()
	months := make([]textMonth, 0, len(a.months))
	for _, m := range a.months {
		months = append(months, *m)
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Month < months[j].Month })
	days := make([]textDay, 0, len(a.days))
	for _, day := range a.days {
		days = append(days, *day)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	return map[string]interface{}{"chat": name, "self": a.self.report(), "other": a.other.report(), "first": a.first, "last": a.last, "months": months, "daily": days, "long_threshold": threshold}
}

// Empty chat produces one comparison row per conversation, with a single ordered scan.
func (d *DB) TextStats(chat string, threshold int, bounds ...int64) map[string]interface{} {
	d.mu.RLock()
	defer d.mu.RUnlock()
	chat, err := d.resolveChatKeyLocked(chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	query := "SELECT " + chatKeyExpr + ",name,is_self,ts,type,content FROM msgs"
	args := []interface{}{}
	where := []string{}
	if chat != "" {
		where = append(where, chatKeyExpr+"=?")
		args = append(args, chat)
	}
	if len(bounds) > 0 && bounds[0] > 0 {
		where = append(where, "ts>=?")
		args = append(args, bounds[0])
	}
	if len(bounds) > 1 && bounds[1] > 0 {
		where = append(where, "ts<?")
		args = append(args, bounds[1])
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY " + chatKeyExpr + ",ts,id"
	rows, err := d.conn.Query(query, args...)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()
	items := make([]map[string]interface{}, 0)
	current, displayName := "", ""
	a := textAnalysis{}
	report := func() map[string]interface{} {
		result := a.report(displayName, threshold)
		result["chat_id"] = current
		return result
	}
	for rows.Next() {
		var key, name, typ, content string
		var sender int
		var ts int64
		if err := rows.Scan(&key, &name, &sender, &ts, &typ, &content); err != nil {
			return map[string]interface{}{"error": err.Error()}
		}
		if key != current && a.hasPrevious {
			items = append(items, report())
			a = textAnalysis{}
		}
		current, displayName = key, name
		a.add(sender, ts, typ, content, threshold)
	}
	if err := rows.Err(); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	if chat != "" {
		if current == "" {
			current, displayName = chat, strings.TrimPrefix(strings.TrimPrefix(chat, "name:"), "user:")
		}
		return report()
	}
	if a.hasPrevious {
		items = append(items, report())
	}
	return map[string]interface{}{"items": items, "long_threshold": threshold}
}
