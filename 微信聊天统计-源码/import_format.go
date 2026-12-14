package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type chatExportMeta struct {
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	Type      string `json:"type"`
	GroupID   string `json:"groupId"`
	OwnerID   string `json:"ownerId"`
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	Talker    string `json:"talker"`
}

type chatExportMember struct {
	PlatformID  string `json:"platformId"`
	AccountName string `json:"accountName"`
	Roles       []struct {
		ID string `json:"id"`
	} `json:"roles"`
}

type chatExportMessage struct {
	Sender         string          `json:"sender"`
	AccountName    string          `json:"accountName"`
	GroupNickname  string          `json:"groupNickname"`
	Timestamp      int64           `json:"timestamp"`
	CreateTime     int64           `json:"createTime"`
	Type           json.RawMessage `json:"type"`
	LocalType      json.RawMessage `json:"localType"`
	Content        *string         `json:"content"`
	RawContent     string          `json:"rawContent"`
	ParsedContent  string          `json:"parsedContent"`
	IsSelf         *flexBool       `json:"is_self"`
	IsSend         *flexBool       `json:"isSend"`
	SenderUsername string          `json:"senderUsername"`
}

func supportedChatExport(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".json" && ext != ".jsonl" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	if ext == ".jsonl" {
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
		for scanner.Scan() {
			head := bytes.TrimSpace(bytes.TrimPrefix(scanner.Bytes(), []byte{0xEF, 0xBB, 0xBF}))
			if len(head) == 0 || head[0] == '#' {
				continue
			}
			var line map[string]json.RawMessage
			if json.Unmarshal(head, &line) != nil {
				return false
			}
			if len(line["_type"]) > 0 {
				var kind string
				_ = json.Unmarshal(line["_type"], &kind)
				return kind == "header" && hasJSONFields(line, "_type", "chatlab", "meta")
			}
			return hasJSONFields(line, "name", "is_self", "ts") ||
				hasJSONFields(line, "name", "isSend", "createTime")
		}
		return false
	}

	_, _, _, _, err = readChatJSONContext(file)
	return err == nil
}

func hasJSONFields(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if len(fields[name]) == 0 {
			return false
		}
	}
	return true
}

func walkImportRows(path string, visit func(JSONLRow, bool) error) (int64, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return walkChatJSON(path, visit)
	case ".jsonl":
		return walkChatJSONL(path, visit)
	default:
		return 0, errors.New("请选择聊天记录导出文件")
	}
}

func walkChatJSONL(path string, visit func(JSONLRow, bool) error) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var meta chatExportMeta
	members := map[string]bool{}
	var owner string
	var records int64
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		line = bytes.TrimPrefix(line, []byte{0xEF, 0xBB, 0xBF})
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		var header struct {
			LineType string          `json:"_type"`
			Meta     chatExportMeta  `json:"meta"`
			Talker   string          `json:"talker"`
			Message  json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(line, &header); err != nil {
			records++
			if err := visit(JSONLRow{}, false); err != nil {
				return records, err
			}
			continue
		}
		switch header.LineType {
		case "header":
			meta = header.Meta
			if header.Talker != "" {
				meta.Talker = header.Talker
			}
			owner = meta.OwnerID
		case "member":
			var member chatExportMember
			if err := json.Unmarshal(line, &member); err != nil {
				continue
			}
			if member.PlatformID != "" {
				members[member.PlatformID] = true
			}
		case "message":
			var message chatExportMessage
			raw := header.Message
			if len(raw) == 0 {
				raw = line
			}
			if err := json.Unmarshal(raw, &message); err != nil {
				records++
				if err := visit(JSONLRow{}, false); err != nil {
					return records, err
				}
				continue
			}
			records++
			row, valid := normalizeExportMessage(message, meta, owner, members)
			if err := visit(row, valid); err != nil {
				return records, err
			}
		case "":
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(line, &fields)
			if hasJSONFields(fields, "name", "isSend", "createTime") {
				var message chatExportMessage
				var context chatExportMeta
				if err := json.Unmarshal(line, &message); err != nil {
					records++
					if err := visit(JSONLRow{}, false); err != nil {
						return records, err
					}
					continue
				}
				_ = json.Unmarshal(line, &context)
				var legacyUser string
				_ = json.Unmarshal(fields["user"], &legacyUser)
				if context.Talker == "" {
					context.Talker = legacyUser
				}
				records++
				row, valid := normalizeExportMessage(message, context, "", nil)
				if err := visit(row, valid); err != nil {
					return records, err
				}
				continue
			}
			var row JSONLRow
			if err := json.Unmarshal(line, &row); err != nil {
				records++
				if err := visit(JSONLRow{}, false); err != nil {
					return records, err
				}
				continue
			}
			records++
			valid := row.Name != "" || row.User != "" || row.TS > 0 || row.IsSelf != nil
			if err := visit(row, valid); err != nil {
				return records, err
			}
		default:
			continue
		}
	}
	if err := scanner.Err(); err != nil {
		return records, err
	}
	return records, nil
}

func walkChatJSON(path string, visit func(JSONLRow, bool) error) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	meta, members, start, end, err := readChatJSONContext(file)
	if err != nil {
		return 0, err
	}
	// Metadata can follow messages in JSON. A bounded-memory first pass records
	// the array offset, then this pass imports with the complete conversation.
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return 0, err
	}
	decoder := json.NewDecoder(io.LimitReader(file, end-start))
	if _, err := decoder.Token(); err != nil {
		return 0, err
	}
	var records int64
	for decoder.More() {
		var message chatExportMessage
		if err := decoder.Decode(&message); err != nil {
			return records, fmt.Errorf("第 %d 条聊天记录无法读取", records+1)
		}
		records++
		row, valid := normalizeExportMessage(message, meta, meta.OwnerID, members)
		if err := visit(row, valid); err != nil {
			return records, err
		}
	}
	return records, nil
}

func readChatJSONContext(file *os.File) (chatExportMeta, map[string]bool, int64, int64, error) {
	var meta chatExportMeta
	members := map[string]bool{}
	fail := func(message string) (chatExportMeta, map[string]bool, int64, int64, error) {
		return meta, members, 0, 0, errors.New(message)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return meta, members, 0, 0, err
	}
	reader := bufio.NewReader(file)
	var bom int64
	if prefix, err := reader.Peek(3); err == nil && bytes.Equal(prefix, []byte{0xEF, 0xBB, 0xBF}) {
		_, _ = reader.Discard(3)
		bom = 3
	}
	decoder := json.NewDecoder(reader)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return fail("这不是可识别的微信聊天导出文件")
	}

	var talker, rootName string
	var start, end int64
	seenMessages := false
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return fail("聊天导出文件结构不完整")
		}
		key, ok := keyToken.(string)
		if !ok {
			return fail("聊天导出文件字段无效")
		}
		switch key {
		case "meta":
			if err := decoder.Decode(&meta); err != nil {
				return fail("无法读取会话信息")
			}
		case "talker":
			_ = decoder.Decode(&talker)
		case "name", "displayName":
			_ = decoder.Decode(&rootName)
		case "members":
			memberToken, err := decoder.Token()
			if err != nil || memberToken != json.Delim('[') {
				return fail("成员列表格式无效")
			}
			for decoder.More() {
				var member chatExportMember
				if err := decoder.Decode(&member); err != nil {
					return fail("成员信息无法读取")
				}
				if member.PlatformID != "" {
					members[member.PlatformID] = true
				}
			}
			if _, err := decoder.Token(); err != nil {
				return fail("成员列表未结束")
			}
		case "messages":
			if seenMessages {
				return fail("聊天记录列表重复")
			}
			seenMessages = true
			start = decoder.InputOffset() + bom
			// InputOffset points just after the key, before the colon.
			for {
				var b [1]byte
				if _, err := file.ReadAt(b[:], start); err != nil {
					return fail("聊天记录列表格式无效")
				}
				if b[0] == '[' {
					break
				}
				if b[0] != ':' && b[0] != ' ' && b[0] != '\t' && b[0] != '\r' && b[0] != '\n' {
					return fail("聊天记录列表格式无效")
				}
				start++
			}
			messageToken, err := decoder.Token()
			if err != nil || messageToken != json.Delim('[') {
				return fail("聊天记录列表格式无效")
			}
			for decoder.More() {
				if err := skipJSONValue(decoder); err != nil {
					return fail("聊天记录内容无法读取")
				}
			}
			if _, err := decoder.Token(); err != nil {
				return fail("聊天记录列表未结束")
			}
			end = decoder.InputOffset() + bom
		default:
			if err := skipJSONValue(decoder); err != nil {
				return fail("聊天导出文件字段无法读取")
			}
		}
	}
	if _, err := decoder.Token(); err != nil {
		return fail("聊天导出文件没有正常结束")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fail("聊天导出文件末尾存在多余内容")
	}
	if !seenMessages {
		return fail("文件里没有找到聊天记录列表")
	}
	if meta.Talker == "" {
		meta.Talker = talker
	}
	if meta.Name == "" {
		meta.Name = rootName
	}
	if meta.Name == "" && meta.Talker == "" && meta.GroupID == "" && meta.SessionID == "" {
		return fail("文件缺少会话名称或会话编号")
	}
	return meta, members, start, end, nil
}

func skipJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		for decoder.More() {
			if _, err := decoder.Token(); err != nil {
				return err
			}
			if err := skipJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
	case '[':
		for decoder.More() {
			if err := skipJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
	return err
}

func normalizeExportMessage(message chatExportMessage, meta chatExportMeta, owner string, members map[string]bool) (JSONLRow, bool) {
	name := strings.TrimSpace(meta.Name)
	if name == "" {
		name = strings.TrimSpace(meta.Talker)
	}
	if name == "" {
		name = "未知会话"
	}
	user := meta.GroupID
	if user == "" {
		user = meta.SessionID
	}
	if user == "" {
		user = meta.ID
	}
	if user == "" {
		user = meta.Talker
	}
	if user == "" && meta.Type != "group" {
		ownerID := owner
		if ownerID == "" {
			ownerID = meta.OwnerID
		}
		for member := range members {
			if member != ownerID {
				if user != "" {
					user = ""
					break
				}
				user = member
			}
		}
	}

	self := message.IsSelf
	if self == nil {
		self = message.IsSend
	}
	if self == nil {
		ownerID := owner
		if ownerID == "" {
			ownerID = meta.OwnerID
		}
		sender := message.Sender
		if sender == "" {
			sender = message.SenderUsername
		}
		if ownerID != "" && sender != "" {
			value := flexBool(sender == ownerID)
			self = &value
		}
	}
	typ := message.Type
	if len(typ) == 0 {
		typ = message.LocalType
	}
	label := exportTypeLabel(typ, len(message.LocalType) > 0 && len(message.Type) == 0)
	ts := message.Timestamp
	if ts == 0 {
		ts = message.CreateTime
	}
	if ts >= 1000000000000 && ts < 100000000000000 {
		ts /= 1000
	}
	content := ""
	if message.Content != nil {
		content = *message.Content
	} else if message.ParsedContent != "" {
		content = message.ParsedContent
	} else {
		content = message.RawContent
	}
	if label == "" && message.Sender == "SYSTEM" {
		label = "系统消息"
	}
	if message.Sender == "SYSTEM" && self == nil {
		value := flexBool(false)
		self = &value
	}
	return JSONLRow{Name: name, User: user, IsSelf: self, TS: ts, Type: label, Content: content}, true
}

func exportTypeLabel(raw json.RawMessage, weflowLocalType bool) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var label string
		if json.Unmarshal(raw, &label) == nil {
			switch strings.ToLower(strings.TrimSpace(label)) {
			case "text":
				return "文本"
			case "image":
				return "图片"
			case "voice", "audio":
				return "语音"
			case "video":
				return "视频"
			case "emoji", "sticker":
				return "表情"
			case "file", "link", "chat-record", "quote", "transfer", "red-packet", "share", "location", "card":
				return "文件/链接/卡片"
			case "call":
				return "音视频通话"
			case "poke":
				return "拍一拍"
			case "system", "recall":
				return "系统消息"
			case "":
				return ""
			default:
				return label
			}
		}
		return ""
	}
	var code int64
	if json.Unmarshal(raw, &code) != nil {
		return ""
	}
	if weflowLocalType {
		known := map[int64]string{
			1: "文本", 3: "图片", 34: "语音", 43: "视频", 47: "表情",
			49: "文件/链接/卡片", 50: "音视频通话", 10000: "系统消息",
		}
		if label, ok := known[code]; ok {
			return label
		}
		return fmt.Sprintf("类型 %d", code)
	}
	known := map[int64]string{
		0: "文本", 1: "图片", 2: "语音", 3: "视频", 4: "文件/链接/卡片",
		5: "表情", 7: "文件/链接/卡片", 8: "位置", 20: "红包", 21: "转账",
		22: "拍一拍", 23: "音视频通话", 24: "文件/链接/卡片", 25: "文本",
		26: "文件/链接/卡片", 27: "联系人", 80: "系统消息", 81: "系统消息",
		99: "其他",
	}
	if label, ok := known[code]; ok {
		return label
	}
	return strconv.FormatInt(code, 10)
}
