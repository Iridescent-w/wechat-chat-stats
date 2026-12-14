package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type screenWord struct {
	Text string `json:"text"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
}

type screenText struct {
	Lines [][]screenWord `json:"lines"`
}

type screenMessage struct {
	Side  string `json:"side"`
	Clock string `json:"clock"`
	Body  string `json:"body"`
}

var screenClock = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d$`)

// Bubble text stays literal, even when it contains names or dates resembling
// transcript headers. A separator in a picture never timestamps a whole group.
func parseScreenMessages(req pasteRequest, now time.Time, analyse bool) (pastePreview, error) {
	var p pastePreview
	if req.Text != "" || len(req.Screen) == 0 || len(req.Screen) > 500 {
		return p, errors.New("一次可以核对 1 到 500 条识别消息")
	}
	day, err := pasteDay(req.Date, now)
	if err != nil {
		return p, err
	}
	missing, size := 0, 0
	for i, m := range req.Screen {
		size += len(m.Body)
		if size > maxPasteBytes {
			return p, errors.New("识别内容超过 2 MB，请分批添加")
		}
		row := pasteRow{Sender: m.Side, Content: strings.TrimSpace(m.Body)}
		if (m.Side != "我" && m.Side != "对方") || row.Content == "" || strings.ContainsRune(m.Body, 0) {
			return p, fmt.Errorf("请核对第 %d 条的发言人和正文，空行可以删除", i+1)
		}
		if m.Clock == "" {
			missing++
		} else {
			if !screenClock.MatchString(m.Clock) {
				return p, fmt.Errorf("第 %d 条的时刻无效", i+1)
			}
			if _, err := row.setTime(m.Clock, "", day, now); err != nil {
				return p, err
			}
		}
		p.Rows = append(p.Rows, row)
	}
	p.summarize(analyse)
	p.NeedsDate = missing == 0
	if missing > 0 {
		p.Issue = fmt.Sprintf("本次分析包含 %d 条没有时刻的消息，未写入历史。", missing)
	} else if day == "" {
		p.Issue = "请确认这些消息属于哪一天。跨天记录请分开添加。"
	}
	return p, nil
}

var screenInProgress = make(chan struct{}, 1)

func readScreenPNG(body io.Reader) (image.Image, error) {
	const limit = 12 << 20
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(raw) > limit {
		return nil, errors.New("图片太大，请缩小选区再试")
	}
	size, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || size.Width < 40 || size.Height < 32 || size.Width > 4000 || size.Height > 4000 || size.Width*size.Height > 8_000_000 {
		return nil, errors.New("选区大小不合适，请重新框选聊天内容")
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("截图没有读完整，请重新选择")
	}
	return img, nil
}

func handleScreenText(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, reason string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": reason})
	}
	if r.Header.Get("Content-Type") != "image/png" || r.Header.Get("X-Chat-Selection") != "1" {
		fail(http.StatusBadRequest, "请从页面选择微信聊天区域")
		return
	}
	select {
	case screenInProgress <- struct{}{}:
		defer func() { <-screenInProgress }()
	default:
		fail(http.StatusConflict, "上一张截图仍在识别，请稍后再试")
		return
	}
	img, err := readScreenPNG(r.Body)
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	result, err := recognizeScreen(ctx, img)
	if err != nil {
		fail(http.StatusServiceUnavailable, err.Error())
		return
	}
	for _, line := range result.Lines {
		for _, word := range line {
			if strings.TrimSpace(word.Text) != "" {
				_ = json.NewEncoder(w).Encode(result)
				return
			}
		}
	}
	fail(http.StatusUnprocessableEntity, "选区中没有识别到文字。请放大微信窗口或重新框选。")
}
