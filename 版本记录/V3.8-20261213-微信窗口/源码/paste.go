package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxPasteBytes = 2 << 20
	maxPasteRows  = 10000
	pasteDate     = `(?:\d{4}[-/.年]\d{1,2}[-/.月]\d{1,2}日?|今天|昨天|前天)`
	pasteTime     = `(?:(?:凌晨|早上|上午|中午|下午|晚上)\s*)?\d{1,2}[:：]\d{2}(?:[:：]\d{2})?`
	pasteStamp    = `(?:` + pasteDate + `\s+)?` + pasteTime
)

var (
	dateLine        = regexp.MustCompile(`^[-=—\s]*(` + pasteDate + `)[-=—\s]*$`)
	nameFirst       = regexp.MustCompile(`^(.{1,100}?)(?:\s+|[：:]\s*|\s*[\[【(（]\s*)(` + pasteStamp + `)\s*[\]】)）]?(?:\s*[：:]\s*(.*))?$`)
	timeFirst       = regexp.MustCompile(`^[\[【(（]?(` + pasteStamp + `)(?:[\]】)）]\s*|\s+)([^:：]{1,100}?)(?:\s*[：:]\s*(.*))?$`)
	noTime          = regexp.MustCompile(`^([^:：\t]{1,70})[：:]\s*(.*)$`)
	dateParts       = regexp.MustCompile(`^(\d{4})[-/.年](\d{1,2})[-/.月](\d{1,2})日?$`)
	stampParts      = regexp.MustCompile(`^(?:(` + pasteDate + `)\s+)?(凌晨|早上|上午|中午|下午|晚上)?\s*(\d{1,2})[:：](\d{2})(?:[:：](\d{2}))?$`)
	transcriptTitle = regexp.MustCompile(`^(?:以下是.*聊天记录|.{1,160}的聊天记录(?:如下)?|.{1,160}聊天记录如下)[：:]?$`)
	mediaLabels     = map[string]string{"[图片]": "图片", "[视频]": "视频", "[语音]": "语音", "[表情]": "表情", "[动画表情]": "表情", "[文件]": "文件/链接/卡片", "[语音通话]": "音视频通话", "[视频通话]": "音视频通话"}
)

type pasteRequest struct {
	Text   string          `json:"text"`
	Date   string          `json:"date"`
	Self   string          `json:"self"`
	NoSelf bool            `json:"no_self"`
	Chat   string          `json:"chat"`
	Name   string          `json:"name"`
	Screen []screenMessage `json:"screen,omitempty"`
}

type pasteRow struct {
	Sender    string `json:"sender"`
	When      string `json:"when"`
	Content   string `json:"content"`
	Type      string `json:"type"`
	ts        int64
	precision int
}

type pastePerson struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
	Chars int    `json:"chars"`
}

type pastePreview struct {
	Rows       []pasteRow    `json:"rows"`
	People     []pastePerson `json:"people"`
	Characters int           `json:"characters"`
	Words      []termCount   `json:"words,omitempty"`
	Han        []termCount   `json:"han,omitempty"`
	NeedsDate  bool          `json:"needs_date"`
	MinuteOnly int           `json:"minute_only"`
	Issue      string        `json:"issue,omitempty"`
	Plain      bool          `json:"plain"`
}

func pasteDay(value string, now time.Time) (string, error) {
	switch value {
	case "":
		return "", nil
	case "今天", "昨天", "前天":
		offset := map[string]int{"今天": 0, "昨天": -1, "前天": -2}[value]
		return now.AddDate(0, 0, offset).Format("2006-01-02"), nil
	}
	p := dateParts.FindStringSubmatch(value)
	if p == nil {
		return "", errors.New("日期需要包含年、月、日")
	}
	day := fmt.Sprintf("%04d-%02d-%02d", atoi(p[1]), atoi(p[2]), atoi(p[3]))
	if _, err := time.Parse("2006-01-02", day); err != nil || day < "2000-01-01" || day > "2100-12-31" {
		return "", errors.New("日期无效，请核对年、月、日")
	}
	return day, nil
}

func (row *pasteRow) setTime(stamp, section, fallback string, now time.Time) (bool, error) {
	parts := stampParts.FindStringSubmatch(stamp)
	if parts == nil {
		return false, errors.New("时间格式无法识别")
	}
	day, err := pasteDay(parts[1], now)
	if err != nil {
		return false, err
	}
	if day == "" {
		day = section
	}
	needsDate := day == ""
	if needsDate {
		day = fallback
	}
	hour, minute, second := atoi(parts[3]), atoi(parts[4]), atoi(parts[5])
	if parts[2] != "" {
		if hour > 12 || (hour == 0 && parts[2] != "凌晨") {
			return false, errors.New("请核对上午、下午与小时")
		}
		switch parts[2] {
		case "凌晨", "早上", "上午":
			hour %= 12
		case "中午":
			if hour < 6 {
				hour += 12
			}
		case "下午", "晚上":
			if hour < 12 {
				hour += 12
			}
		}
	}
	if hour >= 24 || minute >= 60 || second >= 60 {
		return false, errors.New("时间超出有效范围")
	}
	clock := fmt.Sprintf("%02d:%02d", hour, minute)
	row.precision = 60
	if parts[5] != "" {
		clock += fmt.Sprintf(":%02d", second)
		row.precision = 1
	}
	row.When = clock
	if day != "" {
		row.When = day + " " + clock
		t, err := time.ParseInLocation("2006-01-02 15:04:05", fmt.Sprintf("%s %02d:%02d:%02d", day, hour, minute, second), now.Location())
		if err != nil {
			return false, errors.New("日期或时间无效")
		}
		row.ts = t.Unix()
	}
	return needsDate, nil
}

func pasteHeader(line string) (sender, stamp, body string) {
	if len(line) > 1024 {
		return
	}
	if p := timeFirst.FindStringSubmatch(line); p != nil {
		return strings.TrimSpace(p[2]), p[1], p[3]
	}
	if p := nameFirst.FindStringSubmatch(line); p != nil {
		return strings.TrimSpace(p[1]), p[2], p[3]
	}
	return
}

// First split at time-bearing headers. Colons inside a multi-line body are
// ordinary text. Sender-only transcripts can be analysed but never persisted.
func parsePaste(req pasteRequest, now time.Time, analyse bool) (pastePreview, error) {
	var result pastePreview
	if req.Screen != nil {
		return parseScreenMessages(req, now, analyse)
	}
	if len(req.Text) > maxPasteBytes {
		return result, errors.New("这段聊天超过 2 MB，请分几次复制")
	}
	text := strings.TrimSpace(strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(req.Text, "\r\n", "\n"), "\r", "\n"), "\ufeff"))
	if text == "" || strings.ContainsRune(text, 0) {
		return result, errors.New("没有可用的文字，请在微信里选择聊天消息后复制")
	}
	fallback, err := pasteDay(req.Date, now)
	if err != nil {
		return result, err
	}
	lines := strings.Split(text, "\n")
	timed := false
	for _, line := range lines {
		if sender, _, _ := pasteHeader(strings.TrimSpace(line)); sender != "" {
			timed = true
			break
		}
	}
	section := ""
	start := -1
	var leading bool
	finish := func(end int) error {
		if start < 0 {
			return nil
		}
		row := &result.Rows[len(result.Rows)-1]
		row.Content = strings.TrimSpace(row.Content + "\n" + strings.Join(lines[start:end], "\n"))
		if row.Content == "" {
			return fmt.Errorf("第 %d 条消息没有正文，请检查是否复制完整", len(result.Rows))
		}
		start = -1
		return nil
	}
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if start < 0 && len(result.Rows) == 0 && (transcriptTitle.MatchString(line) || line == "Dear:" || line == "Dear：" || strings.Trim(line, "—-=") == "") {
			continue
		}
		if p := dateLine.FindStringSubmatch(line); p != nil && timed {
			if err := finish(i); err != nil {
				return result, err
			}
			section, err = pasteDay(p[1], now)
			if err != nil {
				return result, fmt.Errorf("第 %d 行的日期有误，请核对", i+1)
			}
			continue
		}
		var sender, stamp, body string
		if timed {
			sender, stamp, body = pasteHeader(line)
		} else if p := noTime.FindStringSubmatch(line); p != nil && !strings.HasPrefix(p[2], "//") {
			sender, body = strings.TrimSpace(p[1]), p[2]
		}
		if sender == "" {
			if start < 0 {
				leading = true
			}
			continue
		}
		if err := finish(i); err != nil {
			return result, err
		}
		if len(result.Rows) >= maxPasteRows {
			return result, errors.New("一次最多预览 10,000 条消息，请分批添加")
		}
		row := pasteRow{Sender: sender, Content: body}
		if timed {
			required, err := row.setTime(stamp, section, fallback, now)
			if err != nil {
				return result, fmt.Errorf("第 %d 行%s", i+1, err)
			}
			result.NeedsDate = result.NeedsDate || required
		}
		result.Rows = append(result.Rows, row)
		start = i + 1
	}
	if err := finish(len(lines)); err != nil {
		return result, err
	}
	if len(result.Rows) == 0 || leading {
		if timed {
			return result, errors.New("有文字没有对应的昵称和时间。请检查开头或日期分隔处是否漏选了消息。")
		}
		result = pastePreview{Plain: true, Characters: utf8.RuneCountInString(text), Issue: "只识别到正文，无法确定消息条数、发送人和时间。本次仅分析文字，不写入历史。"}
		if analyse {
			lex := newLexicon()
			for _, line := range lines {
				lex.add(line)
			}
			result.Words = lex.words.top(10, 1)
			result.Han = lex.characters.top(10, 1)
		}
		return result, nil
	}
	result.summarize(analyse)
	if !timed {
		result.Issue = "缺少消息时间。本次仅分析文字和发言分布，不写入历史。"
	} else if result.NeedsDate && fallback == "" {
		result.Issue = "部分消息只有时刻，请确认这些消息的日期。跨天记录请分天粘贴。"
	}
	return result, nil
}

func (result *pastePreview) summarize(analyse bool) {
	var lastClock int64
	byName := make(map[string]int)
	lex := newLexicon()
	for i := range result.Rows {
		row := &result.Rows[i]
		row.Type = mediaLabels[row.Content]
		if row.Type == "" {
			row.Type = "文本"
		}
		if row.precision == 60 {
			result.MinuteOnly++
		}
		if row.ts > 0 {
			if lastClock > row.ts {
				result.Issue = "时间顺序有倒退。请按先后顺序复制，跨天的记录需要带上各自的日期。"
			}
			lastClock = row.ts
		}
		idx, exists := byName[row.Sender]
		if !exists {
			idx = len(result.People)
			byName[row.Sender] = idx
			result.People = append(result.People, pastePerson{Name: row.Sender})
		}
		result.People[idx].Count++
		if row.Type == "文本" {
			count := utf8.RuneCountInString(row.Content)
			result.People[idx].Chars += count
			result.Characters += count
			if analyse {
				lex.add(row.Content)
			}
		}
	}
	if analyse {
		result.Words = lex.words.top(10, 1)
		result.Han = lex.characters.top(10, 1)
	}
}

func (p pastePreview) validate(req pasteRequest) error {
	if p.Issue != "" {
		return errors.New(p.Issue)
	}
	if len(p.Rows) == 0 {
		return errors.New("没有可以保存的聊天消息")
	}
	if req.Screen != nil {
		hasSelf := false
		for _, person := range p.People {
			hasSelf = hasSelf || person.Name == "我"
		}
		if (hasSelf && req.Self != "我") || (!hasSelf && !req.NoSelf) {
			return errors.New("请重新核对左右两侧的发言人")
		}
	}
	if req.NoSelf && req.Self != "" {
		return errors.New("请重新确认自己的昵称")
	}
	if !req.NoSelf {
		for _, person := range p.People {
			if person.Name == req.Self && req.Self != "" {
				return nil
			}
		}
		return errors.New("请选择这段聊天里自己的昵称")
	}
	return nil
}

// Identical messages can occur several times within one displayed minute.
func occurrenceSig(key string, self int, ts int64, typ, content string, n int) string {
	sig := msgSig(key, self, ts, typ, content)
	if n > 1 {
		sig += ":" + strconv.Itoa(n)
	}
	return sig
}

func signatureOccurrence(sig string) int {
	if _, suffix, ok := strings.Cut(sig, ":"); ok {
		if n, err := strconv.Atoi(suffix); err == nil && n > 1 && n <= maxPasteRows {
			return n
		}
	}
	return 0
}
