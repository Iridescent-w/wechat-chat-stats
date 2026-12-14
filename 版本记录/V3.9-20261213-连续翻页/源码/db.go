package main

import (
	"bytes"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// DB SQLite 索引封装
type DB struct {
	conn        *sql.DB
	mu          sync.RWMutex
	indexMu     sync.Mutex
	indexing    atomic.Bool
	statusMu    sync.RWMutex
	importState ImportState
	source      string
	count       int64
}

type ImportState struct {
	Kind          string `json:"kind,omitempty"`
	Indexing      bool   `json:"indexing"`
	Processed     int64  `json:"processed"`
	Estimated     int64  `json:"estimated"`
	Valid         int64  `json:"valid"`
	Imported      int64  `json:"imported"`
	Duplicates    int64  `json:"duplicates"`
	Invalid       int64  `json:"invalid"`
	MissingTS     int64  `json:"missing_timestamp"`
	MissingSender int64  `json:"missing_sender"`
	Count         int64  `json:"count"`
	Oldest        int64  `json:"oldest"`
	Newest        int64  `json:"newest"`
	StartedAt     string `json:"started_at,omitempty"`
	FinishedAt    string `json:"finished_at,omitempty"`
	Error         string `json:"error,omitempty"`
}

func (d *DB) addImportCount(update func(*ImportState)) {
	d.statusMu.Lock()
	update(&d.importState)
	d.statusMu.Unlock()
}

func (d *DB) setImportError(message string) {
	d.addImportCount(func(state *ImportState) { state.Error = message })
}

func OpenDB(path string) (*DB, error) {
	conn, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1) // 单写
	d := &DB{conn: conn}
	var ftsTableExists int
	if err := conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='msgs_fts'").Scan(&ftsTableExists); err != nil {
		conn.Close()
		return nil, err
	}
	for _, query := range []string{
		"CREATE TABLE IF NOT EXISTS msgs(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, chat_key TEXT NOT NULL DEFAULT '', is_self INTEGER, ts INTEGER, type TEXT, content TEXT, sig TEXT UNIQUE)",
		"CREATE INDEX IF NOT EXISTS idx_name ON msgs(name)",
		"CREATE INDEX IF NOT EXISTS idx_ts ON msgs(ts)",
		"CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT)",
		"CREATE VIRTUAL TABLE IF NOT EXISTS msgs_fts USING fts5(content, name, tokenize='trigram')",
	} {
		if _, err := conn.Exec(query); err != nil {
			conn.Close()
			return nil, err
		}
	}
	var chatKeyColumn int
	if err := conn.QueryRow("SELECT COUNT(*) FROM pragma_table_info('msgs') WHERE name='chat_key'").Scan(&chatKeyColumn); err != nil {
		conn.Close()
		return nil, err
	}
	if chatKeyColumn == 0 {
		if _, err := conn.Exec("ALTER TABLE msgs ADD COLUMN chat_key TEXT NOT NULL DEFAULT ''"); err != nil {
			conn.Close()
			return nil, err
		}
	}
	var precisionColumn int
	if err := conn.QueryRow("SELECT COUNT(*) FROM pragma_table_info('msgs') WHERE name='minute_only'").Scan(&precisionColumn); err != nil {
		conn.Close()
		return nil, err
	}
	if precisionColumn == 0 {
		if _, err := conn.Exec("ALTER TABLE msgs ADD COLUMN minute_only INTEGER NOT NULL DEFAULT 0"); err != nil {
			conn.Close()
			return nil, err
		}
	}
	if _, err := conn.Exec("UPDATE msgs SET chat_key='name:'||name WHERE chat_key='' "); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Exec("CREATE INDEX IF NOT EXISTS idx_chat_timeline ON msgs(" + chatKeyExpr + ",ts,id)"); err != nil {
		conn.Close()
		return nil, err
	}
	if ftsTableExists == 0 {
		if _, err := conn.Exec("DELETE FROM meta WHERE k IN ('fts_done','fts_cursor')"); err != nil {
			conn.Close()
			return nil, err
		}
	}
	d.mu.RLock()
	row := d.conn.QueryRow("SELECT COUNT(*) FROM msgs")
	if err := row.Scan(&d.count); err != nil {
		d.count = 0
	}
	d.mu.RUnlock()
	d.source = d.metaGet("last_import_source")
	d.importState = d.lastSuccessfulImport()
	return d, nil
}

func (d *DB) lastSuccessfulImport() ImportState {
	var state ImportState
	if json.Unmarshal([]byte(d.metaGet("last_import_summary")), &state) != nil || state.Count != d.count {
		return ImportState{Count: d.count}
	}
	return state
}

func (d *DB) Close() {
	if d.conn != nil {
		d.conn.Close()
	}
}
func (d *DB) Exists() bool {
	return d.Count() > 0
}
func (d *DB) Count() int64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.count
}
func (d *DB) Source() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.source
}
func (d *DB) Indexing() bool {
	return d.indexing.Load()
}

func (d *DB) ImportStatus() ImportState {
	d.statusMu.RLock()
	state := d.importState
	d.statusMu.RUnlock()
	state.Indexing = d.indexing.Load()
	if !state.Indexing {
		state.Count = d.Count()
	}
	return state
}

// ---------------- 多源合并去重导入 ----------------

// JSONLSource 一个聊天记录数据源
type JSONLSource struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Lines   int64  `json:"lines,omitempty"`
	ModTime string `json:"mtime"`
}

// Only show counts from completed imports of the same file revision.
func SourceInfos() []JSONLSource {
	outs := []JSONLSource{}
	var counts map[string]int64
	files := supportedExportPaths(dataDir)
	if GDB != nil && !GDB.Indexing() {
		GDB.mu.RLock()
		files = append(files, strings.Split(GDB.source, "|")...)
		_ = json.Unmarshal([]byte(GDB.metaGet("source_lines")), &counts)
		GDB.mu.RUnlock()
	}
	for _, f := range uniquePaths(files) {
		st, err := os.Stat(f)
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 || !supportedChatExport(f) {
			continue
		}
		outs = append(outs, JSONLSource{
			Path:    f,
			Size:    st.Size(),
			Lines:   counts[sourceSig([]string{f})],
			ModTime: st.ModTime().Format("2006-01-02 15:04"),
		})
	}
	sort.Slice(outs, func(i, j int) bool { return outs[i].Size > outs[j].Size })
	return outs
}

func SourcePathsInDataDir() []string {
	return supportedExportPaths(dataDir)
}

func isSupportedExportPath(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".jsonl" || ext == ".json"
}

func supportedExportPaths(dir string) []string {
	files := []string{}
	for _, pattern := range []string{"*.jsonl", "*.json"} {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		files = append(files, matches...)
	}
	sort.Strings(files)
	return uniquePaths(files)
}

func uniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	unique := make([]string, 0, len(paths))
	for _, path := range paths {
		clean := filepath.Clean(path)
		key := strings.ToLower(clean)
		if !seen[key] {
			seen[key] = true
			unique = append(unique, clean)
		}
	}
	return unique
}

// EnsureIndex 单文件导入（兼容旧调用），内部走多源合并
func (d *DB) EnsureIndex(jsonl string, progress func(done, total int64)) {
	d.EnsureIndexMulti([]string{jsonl}, progress)
}

func (d *DB) StartIndexMulti(files []string) bool {
	return d.StartIndexMultiOptions(files, false)
}

func (d *DB) StartIndexMultiOptions(files []string, force bool) bool {
	return d.startIndex(files, force, false)
}

func (d *DB) startIndex(files []string, force, merge bool) bool {
	return d.startImport(files, force, merge, nil)
}

func (d *DB) startImport(files []string, force, merge bool, onFailure func()) bool {
	if !d.indexMu.TryLock() {
		return false
	}
	d.indexing.Store(true)
	d.statusMu.Lock()
	d.importState = ImportState{Indexing: true, Count: d.Count(), StartedAt: time.Now().Format(time.RFC3339)}
	d.statusMu.Unlock()
	go d.runImportLocked(files, nil, force, merge, onFailure)
	return true
}

// flexBool 兼容 JSON 中 is_self 的 true/false 与 1/0 两种写法
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*b = true
		return nil
	case "false":
		*b = false
		return nil
	}
	var x int
	if err := json.Unmarshal(data, &x); err != nil {
		return err
	}
	if x != 0 && x != 1 {
		return fmt.Errorf("发送方必须是 0 或 1")
	}
	*b = x == 1
	return nil
}

// JSONLRow 聊天记录导出行（兼容字段缺失）
type JSONLRow struct {
	Name    string    `json:"name"`
	User    string    `json:"user"`
	IsSelf  *flexBool `json:"is_self"`
	TS      int64     `json:"ts"`
	Type    string    `json:"type"`
	Content string    `json:"content"`
}

func (r *JSONLRow) UnmarshalJSON(data []byte) error {
	type plain JSONLRow
	var decoded struct {
		*plain
		Type json.RawMessage `json:"type"`
	}
	decoded.plain = (*plain)(r)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if len(decoded.Type) == 0 || string(decoded.Type) == "null" {
		r.Type = ""
		return nil
	}
	if decoded.Type[0] == '"' {
		return json.Unmarshal(decoded.Type, &r.Type)
	}
	var code int64
	if err := json.Unmarshal(decoded.Type, &code); err != nil {
		return fmt.Errorf("消息类型必须是文本或整数")
	}
	known := map[int64]string{1: "文本", 3: "图片", 34: "语音", 43: "视频", 47: "表情", 49: "文件/链接/卡片", 50: "音视频通话", 10000: "系统消息"}
	if label, ok := known[code]; ok {
		r.Type = label
	} else {
		r.Type = fmt.Sprintf("类型 %d", code)
	}
	return nil
}

func stableChatKey(user, name string) string {
	if user != "" {
		return "user:" + user
	}
	return "name:" + name
}

const chatKeyExpr = "COALESCE(NULLIF(chat_key,''),'name:'||name)"

// Callers hold mu while resolving legacy display-name requests.
func (d *DB) resolveChatKeyLocked(chat string) (string, error) {
	if chat == "" || strings.HasPrefix(chat, "user:") || strings.HasPrefix(chat, "name:") {
		return chat, nil
	}
	var count int
	var key sql.NullString
	if err := d.conn.QueryRow("SELECT COUNT(DISTINCT "+chatKeyExpr+"),MIN("+chatKeyExpr+") FROM msgs WHERE name=?", chat).Scan(&count, &key); err != nil {
		return "", err
	}
	if count > 1 {
		return "", fmt.Errorf("存在多个同名会话，请从会话列表选择具体联系人")
	}
	if count == 1 {
		return key.String, nil
	}
	return stableChatKey("", chat), nil
}

// parseRow 解析一行；失败时打印采样（前 5 个）便于排查数据格式问题
func parseRow(line []byte, errs *int) (JSONLRow, bool) {
	var r JSONLRow
	line = bytes.TrimPrefix(line, []byte{0xEF, 0xBB, 0xBF})
	if json.Unmarshal(line, &r) != nil {
		if errs != nil && *errs < 5 {
			*errs++
			fmt.Println("JSONL 行解析失败（已隐藏消息内容）")
		}
		return r, false
	}
	return r, true
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (d *DB) buildNameIdentityMap(files []string, counts map[string]int64) (map[string]string, error) {
	idsByName := map[string]map[string]bool{}
	add := func(name, user string) {
		if name == "" || user == "" {
			return
		}
		if idsByName[name] == nil {
			idsByName[name] = map[string]bool{}
		}
		idsByName[name][user] = true
	}
	rows, err := d.conn.Query("SELECT DISTINCT name,chat_key FROM msgs WHERE chat_key LIKE 'user:%'")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, key string
		if err := rows.Scan(&name, &key); err != nil {
			rows.Close()
			return nil, err
		}
		add(name, strings.TrimPrefix(key, "user:"))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		lines, err := walkImportRows(path, func(r JSONLRow, valid bool) error {
			if valid && r.TS > 0 && r.IsSelf != nil {
				add(r.Name, r.User)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("读取聊天记录文件失败：%s：%w", filepath.Base(path), err)
		}
		counts[sourceSig([]string{path})] = lines
	}
	unique := map[string]string{}
	for name, ids := range idsByName {
		if len(ids) == 1 {
			for id := range ids {
				unique[name] = id
			}
		}
	}
	return unique, nil
}

// EnsureIndexMulti 从多个 JSONL 合并建立索引，按内容+时间+会话去重
func (d *DB) EnsureIndexMulti(files []string, progress func(done, total int64)) {
	d.indexMu.Lock()
	d.ensureIndexMultiLocked(files, progress, false)
}

func (d *DB) ensureIndexMultiLocked(files []string, progress func(done, total int64), force bool) {
	d.importFilesLocked(files, progress, force, false)
}

func (d *DB) StartMergeIndexMulti(files []string) bool {
	return d.startIndex(files, true, true)
}

func (d *DB) importFilesLocked(files []string, progress func(done, total int64), force, merge bool) {
	d.runImportLocked(files, progress, force, merge, nil)
}

func (d *DB) runImportLocked(files []string, progress func(done, total int64), force, merge bool, onFailure func()) {
	defer d.indexMu.Unlock()
	d.indexing.Store(true)
	d.statusMu.Lock()
	d.importState = ImportState{Indexing: true, Count: d.Count(), StartedAt: time.Now().Format(time.RFC3339)}
	d.statusMu.Unlock()
	defer func() {
		d.statusMu.Lock()
		d.importState.Indexing = false
		d.importState.FinishedAt = time.Now().Format(time.RFC3339)
		failed := d.importState.Error != ""
		d.statusMu.Unlock()
		if failed && onFailure != nil {
			onFailure()
		}
		d.indexing.Store(false)
	}()

	exist := []string{}
	for _, f := range uniquePaths(files) {
		if f == "." {
			continue
		}
		st, err := os.Stat(f)
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			d.setImportError("数据源不存在、为空或无法读取：" + f)
			return
		}
		exist = append(exist, f)
	}
	if len(exist) == 0 {
		d.setImportError("没有可导入的非空 JSONL 数据")
		return
	}
	sort.Strings(exist)

	// 复用检查：DB 有数据 且 已导入的文件集合(含 mtime)与当前一致
	sig := sourceSig(exist)
	d.mu.Lock()
	defer d.mu.Unlock()
	has := d.count > 0
	prev := d.metaGet("source_sig")
	if has && prev == sig && !force {
		d.source = strings.Join(exist, "|")
		last := d.lastSuccessfulImport()
		d.addImportCount(func(state *ImportState) { *state = last })
		fmt.Printf("复用已有索引（%d 条），数据源未变化\n", d.count)
		return
	}
	counts := make(map[string]int64)
	nameIdentity, err := d.buildNameIdentityMap(exist, counts)
	if err != nil {
		d.setImportError("读取会话身份失败：" + err.Error())
		return
	}

	fmt.Println("构建聊天索引（多源合并去重）:", exist)
	t0 := time.Now()

	var total, done, processed int64
	for _, lines := range counts {
		total += lines
	}
	var previous map[string]int64
	if json.Unmarshal([]byte(d.metaGet("source_lines")), &previous) == nil {
		for _, path := range SourcePathsInDataDir() {
			key := sourceSig([]string{path})
			if _, current := counts[key]; !current && previous[key] > 0 {
				counts[key] = previous[key]
			}
		}
	}
	d.statusMu.Lock()
	d.importState.Estimated = total
	d.statusMu.Unlock()

	// Publish messages and invalidate FTS together; a failed import keeps the old data.
	tx, err := d.conn.Begin()
	if err != nil {
		fmt.Printf("Begin 失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DROP TABLE IF EXISTS staged_msgs"); err != nil {
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("CREATE TEMP TABLE staged_msgs(name TEXT, chat_key TEXT, is_self INTEGER, ts INTEGER, type TEXT, content TEXT, sig TEXT UNIQUE, legacy_sig TEXT,minute_only INTEGER)"); err != nil {
		d.setImportError(err.Error())
		return
	}
	stmt, err := tx.Prepare("INSERT OR IGNORE INTO staged_msgs(name,chat_key,is_self,ts,type,content,sig,legacy_sig,minute_only) VALUES(?,?,?,?,?,?,?,?,?)")
	if err != nil {
		fmt.Printf("Prepare 失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	defer stmt.Close()
	if merge {
		rows, err := tx.Query("SELECT name," + chatKeyExpr + ",is_self,ts,type,content,COALESCE(sig,''),minute_only FROM msgs ORDER BY id")
		if err != nil {
			d.setImportError(err.Error())
			return
		}
		for rows.Next() {
			var name, key, typ, content, signature string
			var self, minuteOnly int
			var ts int64
			if err := rows.Scan(&name, &key, &self, &ts, &typ, &content, &signature, &minuteOnly); err != nil {
				rows.Close()
				d.setImportError(err.Error())
				return
			}
			if strings.HasPrefix(key, "name:") && nameIdentity[name] != "" {
				key = stableChatKey(nameIdentity[name], name)
			}
			res, err := stmt.Exec(name, key, self, ts, typ, content, occurrenceSig(key, self, ts, typ, content, signatureOccurrence(signature)), nil, minuteOnly)
			if err != nil {
				rows.Close()
				d.setImportError(err.Error())
				return
			}
			aff, _ := res.RowsAffected()
			done += aff
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			d.setImportError(err.Error())
			return
		}
	}
	var pastedMinutes int64
	if err := tx.QueryRow("SELECT COUNT(*) FROM staged_msgs WHERE minute_only=1").Scan(&pastedMinutes); err != nil {
		d.setImportError(err.Error())
		return
	}
	if pastedMinutes > 0 {
		if _, err := tx.Exec("CREATE INDEX staged_minute_lookup ON staged_msgs(chat_key,ts,is_self,type) WHERE minute_only=1"); err != nil {
			d.setImportError(err.Error())
			return
		}
	}
	ins := func(path string) (int64, error) {
		var n int64
		var local ImportState
		flush := func() {
			d.addImportCount(func(s *ImportState) {
				s.Processed += local.Processed
				s.Valid += local.Valid
				s.Imported += local.Imported
				s.Duplicates += local.Duplicates
				s.Invalid += local.Invalid
				s.MissingTS += local.MissingTS
				s.MissingSender += local.MissingSender
				if local.Oldest > 0 && (s.Oldest == 0 || local.Oldest < s.Oldest) {
					s.Oldest = local.Oldest
				}
				if local.Newest > s.Newest {
					s.Newest = local.Newest
				}
			})
			local = ImportState{}
			if progress != nil {
				progress(processed, total)
			}
		}
		_, walkErr := walkImportRows(path, func(r JSONLRow, ok bool) error {
			processed++
			local.Processed++
			if !ok {
				local.Invalid++
				if local.Processed%1000 == 0 {
					flush()
				}
				return nil
			}
			name := r.Name
			if name == "" {
				name = r.User
			}
			if name == "" {
				name = "?"
			}
			ts := r.TS
			if ts <= 0 {
				local.MissingTS++
				if local.Processed%1000 == 0 {
					flush()
				}
				return nil
			}
			if r.IsSelf == nil {
				local.MissingSender++
				if local.Processed%1000 == 0 {
					flush()
				}
				return nil
			}
			local.Valid++
			if local.Oldest == 0 || ts < local.Oldest {
				local.Oldest = ts
			}
			if ts > local.Newest {
				local.Newest = ts
			}
			self := 0
			if bool(*r.IsSelf) {
				self = 1
			}
			userID := r.User
			if userID == "" {
				userID = nameIdentity[name]
			}
			chatKey := stableChatKey(userID, name)
			sig := msgSig(chatKey, self, ts, r.Type, r.Content)
			var legacySig interface{}
			if merge && userID != "" && nameIdentity[name] == "" {
				legacySig = msgSig(stableChatKey("", name), self, ts, r.Type, r.Content)
			}
			if pastedMinutes > 0 {
				// Replace one uncertain copy with its original second-precision
				// message. An already imported original must not consume another copy.
				upgraded, err := tx.Exec(`UPDATE staged_msgs SET name=?,ts=?,sig=?,legacy_sig=?,minute_only=0
					WHERE rowid=(SELECT rowid FROM staged_msgs
						WHERE minute_only=1 AND chat_key=? AND ts=? AND is_self=? AND type=? AND content=?
						AND NOT EXISTS(SELECT 1 FROM staged_msgs WHERE sig=? AND minute_only=0)
						ORDER BY CASE WHEN sig=? THEN 0 ELSE 1 END,rowid LIMIT 1)`,
					name, ts, sig, legacySig, chatKey, ts-ts%60, self, r.Type, r.Content, sig, sig)
				if err != nil {
					return err
				}
				if count, err := upgraded.RowsAffected(); err != nil {
					return err
				} else if count > 0 {
					pastedMinutes--
					local.Duplicates++
					return nil
				}
			}
			res, err := stmt.Exec(name, chatKey, self, ts, r.Type, r.Content, sig, legacySig, 0)
			if err != nil {
				return err
			}
			if aff, _ := res.RowsAffected(); aff > 0 {
				n++
				local.Imported++
			} else {
				local.Duplicates++
			}
			if local.Processed%1000 == 0 {
				flush()
			}
			return nil
		})
		flush()
		return n, walkErr
	}

	for _, f := range exist {
		fmt.Println("导入:", f)
		n, err := ins(f)
		if err != nil {
			fmt.Printf("导入失败，保留原有索引: %v\n", err)
			d.setImportError(err.Error())
			return
		}
		done += n
		fmt.Printf("  本文件 %d 条（累计去重后 %d 条）\n", n, done)
	}

	if sourceSig(exist) != sig {
		fmt.Println("导入期间数据源发生变化，保留原有索引，请等待导出完成后重试")
		d.setImportError("数据源在导入期间发生变化；旧索引已保留，请等待导出完成后重试")
		return
	}
	d.statusMu.RLock()
	validRows := d.importState.Valid
	d.statusMu.RUnlock()
	if validRows == 0 {
		d.setImportError("没有可用记录：需要有效时间和明确的发送方字段；旧索引已保留")
		return
	}
	// A legacy row may be the same message as one in a newly identified export.
	if merge {
		res, err := tx.Exec("DELETE FROM staged_msgs WHERE sig IN (SELECT legacy_sig FROM staged_msgs WHERE legacy_sig IS NOT NULL)")
		if err != nil {
			d.setImportError(err.Error())
			return
		}
		removed, _ := res.RowsAffected()
		done -= removed
		d.addImportCount(func(state *ImportState) {
			state.Imported -= removed
			state.Duplicates += removed
		})
	}
	if _, err := tx.Exec("DELETE FROM msgs"); err != nil {
		fmt.Printf("重建索引失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("INSERT INTO msgs(name,chat_key,is_self,ts,type,content,sig,minute_only) SELECT name,chat_key,is_self,ts,type,content,sig,minute_only FROM staged_msgs ORDER BY rowid"); err != nil {
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("DROP TABLE staged_msgs"); err != nil {
		d.setImportError(err.Error())
		return
	}
	if _, err := tx.Exec("DELETE FROM msgs_fts"); err != nil {
		fmt.Printf("全文索引重置失败: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	importedAt := time.Now().Format(time.RFC3339)
	d.statusMu.RLock()
	summary := d.importState
	d.statusMu.RUnlock()
	summary.Count, summary.Indexing, summary.FinishedAt = done, false, importedAt
	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		d.setImportError(err.Error())
		return
	}
	countsJSON, err := json.Marshal(counts)
	if err != nil {
		d.setImportError(err.Error())
		return
	}
	for key, value := range map[string]string{
		"source_sig":          sig,
		"source_lines":        string(countsJSON),
		"last_import_summary": string(summaryJSON),
		"fts_cursor":          "0",
		"fts_done":            "0",
		"fts_reset":           "1",
		"last_import_at":      importedAt,
		"last_import_source":  strings.Join(exist, "|"),
	} {
		if _, err := tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", key, value); err != nil {
			fmt.Printf("更新索引状态失败: %v\n", err)
			d.setImportError(err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fmt.Printf("提交索引失败，保留原有数据: %v\n", err)
		d.setImportError(err.Error())
		return
	}
	d.count = done
	d.source = strings.Join(exist, "|")
	d.statusMu.Lock()
	d.importState.Count = done
	d.statusMu.Unlock()
	fmt.Printf("索引完成: 去重后 %d 条，耗时 %s\n", done, time.Since(t0).Round(time.Second))
}

type DataSummary struct {
	Count      int64  `json:"count"`
	Oldest     int64  `json:"oldest"`
	Newest     int64  `json:"newest"`
	UnknownTS  int64  `json:"unknown_timestamp"`
	LastImport string `json:"last_import"`
	Identified int64  `json:"identified"`
	NameOnly   int64  `json:"name_only"`
}

func (d *DB) DataSummary() DataSummary {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var summary DataSummary
	_ = d.conn.QueryRow("SELECT COUNT(*),COALESCE(MIN(CASE WHEN ts>0 THEN ts END),0),COALESCE(MAX(CASE WHEN ts>0 THEN ts END),0),COALESCE(SUM(CASE WHEN ts<=0 THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN chat_key LIKE 'user:%' THEN 1 ELSE 0 END),0) FROM msgs").Scan(&summary.Count, &summary.Oldest, &summary.Newest, &summary.UnknownTS, &summary.Identified)
	summary.NameOnly = summary.Count - summary.Identified
	summary.LastImport = d.metaGet("last_import_at")
	return summary
}

func msgSig(name string, self int, ts int64, typ, content string) string {
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d|%s|%s", name, self, ts, typ, content)))
	return hex.EncodeToString(h[:])
}

func sourceSig(files []string) string {
	var b strings.Builder
	b.WriteString("identity-v3;")
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		b.WriteString(f)
		b.WriteString(":")
		b.WriteString(fmt.Sprintf("%d", st.Size()))
		b.WriteString(":")
		b.WriteString(fmt.Sprintf("%d", st.ModTime().UnixNano()))
		b.WriteString(";")
	}
	h := sha1.Sum([]byte(b.String()))
	return hex.EncodeToString(h[:])
}

// ---------------- meta 键值 ----------------

func (d *DB) metaGet(k string) string {
	var v string
	err := d.conn.QueryRow("SELECT v FROM meta WHERE k=?", k).Scan(&v)
	if err != nil {
		return ""
	}
	return v
}

func (d *DB) metaSet(k, v string) {
	d.conn.Exec("CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT)")
	d.conn.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", k, v)
}

// ---------------- 查询 ----------------

type ChatInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Total int64  `json:"total"`
	Self  int64  `json:"self"`
	Other int64  `json:"other"`
}

type ChatFilterOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Chats 会话列表（兼容旧签名：默认 >=30 条、最多 500 个）
func (d *DB) Chats() []ChatInfo {
	return d.Chats2(30, 500)
}

// Chats2 会话列表（minMsgs=最小条数过滤，limit<=0 表示不限）
func (d *DB) Chats2(minMsgs, limit int) []ChatInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	q := "SELECT c.key,(SELECT m.name FROM msgs m WHERE COALESCE(NULLIF(m.chat_key,''),'name:'||m.name)=c.key ORDER BY m.ts DESC,m.id DESC LIMIT 1),c.total,c.self FROM (SELECT " + chatKeyExpr + " AS key,COUNT(*) AS total,SUM(is_self) AS self FROM msgs GROUP BY " + chatKeyExpr + " HAVING COUNT(*) >= ?) c ORDER BY c.total DESC,c.key"
	args := []interface{}{minMsgs}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return []ChatInfo{}
	}
	defer rows.Close()
	chats := []ChatInfo{}
	for rows.Next() {
		var c ChatInfo
		var s sql.NullInt64
		if rows.Scan(&c.ID, &c.Name, &c.Total, &s) == nil {
			c.Self = s.Int64
			c.Other = c.Total - c.Self
			chats = append(chats, c)
		}
	}
	return chats
}

// ensureFTS 确保 FTS5 虚拟表存在（trigram tokenizer 支持中文 3 字子串匹配）
func (d *DB) ensureFTSLocked() error {
	var exists int
	if err := d.conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='msgs_fts'").Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		if _, err := d.conn.Exec("CREATE VIRTUAL TABLE msgs_fts USING fts5(content, name, tokenize='trigram')"); err != nil {
			return err
		}
		_, err := d.conn.Exec("DELETE FROM meta WHERE k IN ('fts_done','fts_cursor')")
		return err
	}
	return nil
}

func (d *DB) ensureFTS() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ensureFTSLocked()
}

// ensureFTSBatch incrementally fills FTS, serialized with imports.
// 只索引文本消息（type='文本'，长度 3-500，排除图片/语音占位与超长文档）
// 返回是否还有更多待回填；游标存 meta(fts_cursor)，完成置 meta(fts_done)=1
func (d *DB) ensureFTSBatch() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn == nil {
		return false
	}
	if err := d.ensureFTSLocked(); err != nil {
		fmt.Printf("全文索引暂不可用，将重试: %v\n", err)
		return false
	}
	var done string
	d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_done'").Scan(&done)
	if done == "1" {
		return false
	}
	if d.metaGet("fts_reset") == "1" {
		if _, err := d.conn.Exec("DELETE FROM msgs_fts"); err != nil {
			return false
		}
		d.metaSet("fts_reset", "0")
	}
	var last int64
	d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_cursor'").Scan(&last)
	rows, err := d.conn.Query("SELECT id, content, name FROM msgs WHERE id > ? AND type='文本' AND length(content) BETWEEN 3 AND 500 ORDER BY id LIMIT 5000", last)
	if err != nil {
		return false
	}
	type frow struct {
		id int64
		c  string
		n  string
	}
	items := []frow{}
	maxID := last
	for rows.Next() {
		var f frow
		if rows.Scan(&f.id, &f.c, &f.n) == nil {
			items = append(items, f)
			if f.id > maxID {
				maxID = f.id
			}
		}
	}
	readErr := rows.Err()
	rows.Close()
	if readErr != nil {
		return false
	}
	if len(items) == 0 {
		d.metaSet("fts_done", "1")
		fmt.Printf("FTS 回填完成\n")
		return false
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return false
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO msgs_fts(rowid, content, name) VALUES(?,?,?)")
	if err != nil {
		fmt.Printf("全文索引写入失败，将重试: %v\n", err)
		return false
	}
	defer stmt.Close()
	for _, f := range items {
		if _, err := stmt.Exec(f.id, f.c, f.n); err != nil {
			return false
		}
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('fts_cursor',?)", maxID); err != nil {
		return false
	}
	if err := tx.Commit(); err != nil {
		return false
	}
	return true
}

// SearchMessages 全文搜索（FTS5 trigram + 分页 + 时间范围 + 类型过滤）
// kw=关键词（3 字以上且 FTS 已回填完成走 FTS，否则 LIKE 回退），page 从 1 开始
func (d *DB) SearchMessages(kw string, page, pageSize int, fromTs, toTs int64, onlyText bool) map[string]interface{} {
	messageType := ""
	if onlyText {
		messageType = "文本"
	}
	return d.SearchMessagesFiltered(kw, "", messageType, -1, page, pageSize, fromTs, toTs)
}

func (d *DB) SearchMessagesFiltered(kw, chat, messageType string, sender, page, pageSize int, fromTs, toTs int64) map[string]interface{} {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 25
	}
	if pageSize > 100 {
		pageSize = 100
	}
	if sender < -1 || sender > 1 {
		return map[string]interface{}{"error": "发送方筛选无效"}
	}
	if err := d.ensureFTS(); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	var err error
	chat, err = d.resolveChatKeyLocked(chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}

	kw = strings.TrimSpace(kw)
	where := "WHERE 1=1"
	args := []interface{}{}
	method := "like"
	if kw != "" {
		r := []rune(kw)
		if len(r) >= 3 {
			var ftsDone string
			d.conn.QueryRow("SELECT v FROM meta WHERE k='fts_done'").Scan(&ftsDone)
			if ftsDone == "1" && !strings.Contains(kw, `"`) {
				method = "fts"
				where += " AND (id IN (SELECT rowid FROM msgs_fts WHERE msgs_fts MATCH ?) OR ((type<>'文本' OR length(content)>500) AND instr(lower(content),lower(?))>0))"
				args = append(args, `content:"`+kw+`"`, kw)
			} else {
				where += " AND instr(lower(content),lower(?))>0"
				args = append(args, kw)
			}
		} else {
			where += " AND instr(lower(content),lower(?))>0"
			args = append(args, kw)
		}
	}
	if chat != "" {
		where += " AND " + chatKeyExpr + "=?"
		args = append(args, chat)
	}
	if messageType != "" {
		where += " AND type = ?"
		args = append(args, messageType)
	}
	if sender >= 0 {
		where += " AND is_self = ?"
		args = append(args, sender)
	}
	if fromTs > 0 {
		where += " AND ts >= ?"
		args = append(args, fromTs)
	}
	if toTs > 0 {
		where += " AND ts < ?"
		args = append(args, toTs)
	}
	var total int64
	if err := d.conn.QueryRow("SELECT COUNT(*) FROM msgs "+where, args...).Scan(&total); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}

	offset := (page - 1) * pageSize
	q := "SELECT COALESCE(NULLIF(chat_key,''),'name:'||name),name,is_self,ts,type,content,minute_only FROM msgs " + where + " ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?"
	rows, err := d.conn.Query(q, append(args, pageSize, offset)...)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()
	type msg struct {
		ChatID     string `json:"chat_id"`
		Chat       string `json:"chat"`
		Self       bool   `json:"self"`
		TS         int64  `json:"ts"`
		MinuteOnly bool   `json:"minute_only,omitempty"`
		Type       string `json:"type"`
		Content    string `json:"-"`
		Excerpt    string `json:"excerpt"`
		Readable   string `json:"readable"`
	}
	msgs := []msg{}
	for rows.Next() {
		var m msg
		var self int
		if rows.Scan(&m.ChatID, &m.Chat, &self, &m.TS, &m.Type, &m.Content, &m.MinuteOnly) == nil {
			m.Self = self == 1
			m.Excerpt = searchExcerpt(m.Content, kw)
			m.Readable = searchReadableContent(m.Type, m.Excerpt)
			msgs = append(msgs, m)
		}
	}
	pages := int(total / int64(pageSize))
	if total%int64(pageSize) != 0 {
		pages++
	}
	return map[string]interface{}{
		"total":    total,
		"page":     page,
		"pages":    pages,
		"msgs":     msgs,
		"method":   method,
		"filters":  map[string]interface{}{"chat": chat, "type": messageType, "sender": sender, "from": fromTs, "to": toTs},
		"analysis": d.searchAnalysis(where, args),
	}
}

type searchMonth struct {
	Month string `json:"month"`
	Count int64  `json:"count"`
}

type searchTypeCount struct {
	Type  string `json:"type"`
	Count int64  `json:"count"`
}

type searchChatCount struct {
	ChatID string `json:"chat_id"`
	Chat   string `json:"chat"`
	Count  int64  `json:"count"`
}

func (d *DB) searchAnalysis(where string, args []interface{}) map[string]interface{} {
	typeCounts := map[string]int64{}
	chatCounts := map[string]int64{}
	chatNames := map[string]string{}
	monthCounts := map[string]int64{}
	var selfCount, otherCount, firstTs, lastTs int64
	rows, err := d.conn.Query("SELECT "+chatKeyExpr+",name,is_self,ts,type FROM msgs "+where+" ORDER BY ts,id", args...)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	var total int64
	for rows.Next() {
		var key, name, typ string
		var isSelf int
		var ts int64
		if rows.Scan(&key, &name, &isSelf, &ts, &typ) != nil {
			continue
		}
		total++
		if isSelf == 1 {
			selfCount++
		} else {
			otherCount++
		}
		typeCounts[typ]++
		chatCounts[key]++
		chatNames[key] = name
		if ts > 0 {
			monthCounts[timeUnix(ts).Format("2006-01")]++
			if firstTs == 0 || ts < firstTs {
				firstTs = ts
			}
			if ts > lastTs {
				lastTs = ts
			}
		}
	}
	rows.Close()
	months := make([]searchMonth, 0, len(monthCounts))
	for month, count := range monthCounts {
		months = append(months, searchMonth{month, count})
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Month < months[j].Month })
	types := make([]searchTypeCount, 0, len(typeCounts))
	for typ, count := range typeCounts {
		types = append(types, searchTypeCount{typ, count})
	}
	sort.Slice(types, func(i, j int) bool {
		if types[i].Count == types[j].Count {
			return types[i].Type < types[j].Type
		}
		return types[i].Count > types[j].Count
	})
	chats := make([]searchChatCount, 0, len(chatCounts))
	for key, count := range chatCounts {
		chats = append(chats, searchChatCount{key, chatNames[key], count})
	}
	sort.Slice(chats, func(i, j int) bool {
		if chats[i].Count == chats[j].Count {
			return chats[i].Chat < chats[j].Chat
		}
		return chats[i].Count > chats[j].Count
	})
	if len(chats) > 8 {
		chats = chats[:8]
	}
	return map[string]interface{}{"total": total, "self": selfCount, "other": otherCount, "months": months, "types": types, "chats": chats, "chat_count": len(chatCounts), "first": firstTs, "last": lastTs}
}

func searchExcerpt(content, keyword string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	runes := []rune(content)
	const limit = 420
	if len(runes) <= limit {
		return content
	}
	position := 0
	if keyword != "" {
		position = strings.Index(strings.ToLower(content), strings.ToLower(keyword))
		if position < 0 {
			position = 0
		}
		position = utf8.RuneCountInString(content[:position])
	}
	start := max(0, position-limit/3)
	end := min(len(runes), start+limit)
	if end-start < limit {
		start = max(0, end-limit)
	}
	result := string(runes[start:end])
	if start > 0 {
		result = "…" + result
	}
	if end < len(runes) {
		result += "…"
	}
	return result
}

func searchReadableContent(messageType, content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	if messageType == "文本" {
		return content
	}
	decoder := xml.NewDecoder(strings.NewReader(content))
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		if chars, ok := token.(xml.CharData); ok {
			text.Write([]byte(chars))
			text.WriteByte(' ')
		}
	}
	readable := strings.Join(strings.Fields(text.String()), " ")
	if readable != "" {
		return searchExcerpt(readable, "")
	}
	if strings.Contains(content, "<msg") || strings.Contains(content, "<appmsg") {
		return "此类消息包含结构化内容，已隐藏原始数据"
	}
	return searchExcerpt(content, "")
}

func (d *DB) SearchFilterOptions() map[string]interface{} {
	d.mu.RLock()
	defer d.mu.RUnlock()
	chats := []ChatFilterOption{}
	rows, err := d.conn.Query("SELECT c.key,(SELECT m.name FROM msgs m WHERE COALESCE(NULLIF(m.chat_key,''),'name:'||m.name)=c.key ORDER BY m.ts DESC,m.id DESC LIMIT 1) FROM (SELECT DISTINCT " + chatKeyExpr + " AS key FROM msgs) c ORDER BY 2 COLLATE NOCASE,c.key")
	if err == nil {
		for rows.Next() {
			var chat ChatFilterOption
			if rows.Scan(&chat.ID, &chat.Name) == nil {
				chats = append(chats, chat)
			}
		}
		rows.Close()
	}
	types := []string{}
	rows, err = d.conn.Query("SELECT DISTINCT type FROM msgs WHERE type<>'' ORDER BY type COLLATE NOCASE")
	if err == nil {
		for rows.Next() {
			var value string
			if rows.Scan(&value) == nil {
				types = append(types, value)
			}
		}
		rows.Close()
	}
	return map[string]interface{}{"chats": chats, "types": types}
}

// Export 导出会话
func (d *DB) Export(chat, format string) map[string]interface{} {
	d.mu.RLock()
	defer d.mu.RUnlock()
	chat, err := d.resolveChatKeyLocked(chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	rows, err := d.conn.Query("SELECT is_self, ts, type, content FROM msgs WHERE "+chatKeyExpr+"=? ORDER BY ts,id", chat)
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()
	type msg struct {
		Self    bool   `json:"self"`
		TS      int64  `json:"ts"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	msgs := []msg{}
	for rows.Next() {
		var m msg
		var self int
		if err := rows.Scan(&self, &m.TS, &m.Type, &m.Content); err != nil {
			return map[string]interface{}{"error": err.Error()}
		}
		m.Self = self == 1
		msgs = append(msgs, m)
	}
	// 写出文件
	out := filepath.Join(dataDir, fmt.Sprintf("export_%s.%s", safeName(chat), format))
	if err := rows.Err(); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	data, err := json.MarshalIndent(msgs, "", "  ")
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	if format == "json" {
		if err := os.WriteFile(out, data, 0600); err != nil {
			return map[string]interface{}{"error": err.Error()}
		}
	}
	return map[string]interface{}{"count": len(msgs), "file": out}
}

func safeName(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			out = append(out, '_')
		} else {
			out = append(out, r)
		}
	}
	return string(out)
}
