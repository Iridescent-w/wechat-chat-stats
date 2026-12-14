package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

type pasteResult struct {
	Chat  string      `json:"chat"`
	State ImportState `json:"import"`
}

type pasteInputError string

func (s pasteInputError) Error() string { return string(s) }

func (p pastePreview) fingerprint() string {
	h := sha256.New()
	for _, row := range p.Rows {
		fmt.Fprintf(h, "%q %d %d %q %q\n", row.Sender, row.ts, row.precision, row.Type, row.Content)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func pasteTarget(ctx context.Context, tx *sql.Tx, req pasteRequest) (string, string, error) {
	if req.Chat != "" {
		var name string
		err := tx.QueryRowContext(ctx, "SELECT name FROM msgs WHERE "+chatKeyExpr+"=? ORDER BY ts DESC,id DESC LIMIT 1", req.Chat).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", pasteInputError("这个会话已不存在，请刷新后重新选择")
		}
		return req.Chat, name, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsAny(name, "\r\n\x00") {
		return "", "", pasteInputError("请为新会话填写一个简短的名字")
	}
	var found bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM msgs WHERE name=?)", name).Scan(&found)
	if err != nil {
		return "", "", err
	}
	if found {
		return "", "", pasteInputError("已有同名会话。请在列表中明确选择要更新的会话，或给新会话换个名字。")
	}
	return stableChatKey("", name), name, nil
}

// Append only after the sender mapping and target have been confirmed. FTS
// continues from its current cursor, so a small paste never rebuilds history.
func (d *DB) importPaste(ctx context.Context, req pasteRequest, p pastePreview) (pasteResult, error) {
	var result pasteResult
	if err := p.validate(req); err != nil {
		return result, pasteInputError(err.Error())
	}
	if !d.indexMu.TryLock() {
		return result, errDataBusy
	}
	defer d.indexMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	tx, err := d.conn.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	key, name, err := pasteTarget(ctx, tx, req)
	if err != nil {
		return result, err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO msgs(name,chat_key,is_self,ts,type,content,sig,minute_only) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(sig) DO NOTHING`)
	if err != nil {
		return result, err
	}
	defer stmt.Close()
	existing, err := tx.PrepareContext(ctx, "SELECT COUNT(*) FROM msgs WHERE "+chatKeyExpr+"=? AND ts>=? AND ts<? AND is_self=? AND type=? AND content=?")
	if err != nil {
		return result, err
	}
	defer existing.Close()
	total := int64(len(p.Rows))
	state := ImportState{Kind: "paste", StartedAt: time.Now().Format(time.RFC3339), Estimated: total, Processed: total, Valid: total, Oldest: p.Rows[0].ts, Newest: p.Rows[total-1].ts}
	if req.Screen != nil {
		state.Kind = "screen"
	}
	seen := make(map[string]int)
	stored := make(map[string]int)
	for _, row := range p.Rows {
		if row.ts <= 0 || (row.precision != 1 && row.precision != 60) {
			return result, pasteInputError("消息时间不完整，请重新预览")
		}
		self := 0
		if !req.NoSelf && req.Self == row.Sender {
			self = 1
		}
		base := msgSig(key, self, row.ts, row.Type, row.Content)
		seen[base]++
		if row.precision == 60 {
			// A previous file import may have supplied the original seconds.
			if _, ok := stored[base]; !ok {
				var count int
				if err := existing.QueryRowContext(ctx, key, row.ts, row.ts+60, self, row.Type, row.Content).Scan(&count); err != nil {
					return result, err
				}
				stored[base] = count
			}
			if seen[base] <= stored[base] {
				state.Duplicates++
				continue
			}
		}
		sig := occurrenceSig(key, self, row.ts, row.Type, row.Content, seen[base])
		res, err := stmt.ExecContext(ctx, name, key, self, row.ts, row.Type, row.Content, sig, row.precision == 60)
		if err != nil {
			return result, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result, err
		}
		state.Imported += n
		state.Duplicates += 1 - n
	}
	state.Count = d.count + state.Imported
	state.FinishedAt = time.Now().Format(time.RFC3339)
	summary, err := json.Marshal(state)
	if err != nil {
		return result, err
	}
	meta := map[string]string{"last_import_summary": string(summary), "last_import_at": state.FinishedAt}
	if state.Imported > 0 {
		meta["fts_done"] = "0"
	}
	for k, v := range meta {
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", k, v); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	d.count = state.Count
	d.statusMu.Lock()
	d.importState = state
	d.statusMu.Unlock()
	return pasteResult{key, state}, nil
}

func handlePaste(w http.ResponseWriter, r *http.Request, save bool) {
	fail := func(code int, message string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	var req struct {
		pasteRequest
		Preview string `json:"preview"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
		fail(http.StatusBadRequest, "无法读取这段聊天，请分批粘贴纯文字")
		return
	}
	p, err := parsePaste(req.pasteRequest, time.Now(), !save)
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	if !save {
		_ = json.NewEncoder(w).Encode(struct {
			pastePreview
			Preview string `json:"preview"`
		}{p, p.fingerprint()})
		return
	}
	if req.Preview != p.fingerprint() {
		fail(http.StatusConflict, "聊天内容或日期已经改变，请重新预览后再保存")
		return
	}
	res, err := GDB.importPaste(r.Context(), req.pasteRequest, p)
	if err != nil {
		var input pasteInputError
		switch {
		case errors.Is(err, errDataBusy):
			fail(http.StatusConflict, err.Error())
		case errors.As(err, &input):
			fail(http.StatusBadRequest, err.Error())
		default:
			fail(http.StatusInternalServerError, "保存没有完成，原有记录未更改。请检查磁盘空间并重试。")
		}
		return
	}
	_ = json.NewEncoder(w).Encode(res)
}
