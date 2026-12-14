package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeChatExportFixture(t *testing.T, name, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readExportRows(t *testing.T, path string) []JSONLRow {
	t.Helper()
	var rows []JSONLRow
	_, err := walkImportRows(path, func(row JSONLRow, valid bool) error {
		if valid {
			rows = append(rows, row)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestChatLabJSONAndBOM(t *testing.T) {
	path := writeChatExportFixture(t, "chatlab.json", "\ufeff"+`{
		"meta":{"name":"Friend","type":"private","ownerId":"self-id","sessionId":"session-id"},
		"members":[
			{"platformId":"self-id","accountName":"Me"},
			{"platformId":"friend-id","accountName":"Friend","roles":[{"id":"owner"}]}
		],
		"messages":[
			{"sender":"self-id","timestamp":1700000000,"type":"text","content":"hello"},
			{"sender":"friend-id","timestamp":1700000001,"type":22,"content":"poke"}
		]
	}`)
	if !supportedChatExport(path) {
		t.Fatal("ChatLab JSON with a UTF-8 BOM was not recognized")
	}
	rows := readExportRows(t, path)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].Name != "Friend" || rows[0].User != "session-id" || rows[0].IsSelf == nil || !bool(*rows[0].IsSelf) {
		t.Fatalf("wrong self row: %+v", rows[0])
	}
	if rows[1].IsSelf == nil || bool(*rows[1].IsSelf) || rows[1].Type != "拍一拍" {
		t.Fatalf("wrong friend row or numeric message type: %+v", rows[1])
	}
}

func TestChatLabJSONMetadataAfterMessages(t *testing.T) {
	path := writeChatExportFixture(t, "reordered.json", `{
		"messages":[{"sender":"self-id","timestamp":1700000000000,"type":"text","content":"hello"}],
		"meta":{"name":"Friend","type":"private","ownerId":"self-id","sessionId":"session-id"}
	}`)
	if !supportedChatExport(path) {
		t.Fatal("ChatLab JSON with metadata after messages was not recognized")
	}
	rows := readExportRows(t, path)
	if len(rows) != 1 || rows[0].Name != "Friend" || rows[0].TS != 1700000000 || rows[0].IsSelf == nil || !bool(*rows[0].IsSelf) {
		t.Fatalf("wrong reordered or millisecond timestamp row: %+v", rows)
	}
}

func TestChatLabJSONLWithHeaderMembersAndBOM(t *testing.T) {
	path := writeChatExportFixture(t, "chatlab.jsonl", "\ufeff"+`{"_type":"header","chatlab":{"version":"0.0.2"},"meta":{"name":"Friend","type":"private","ownerId":"self-id","sessionId":"session-id"}}`+"\n"+
		`{"_type":"member","platformId":"self-id","accountName":"Me"}`+"\n"+
		`{"_type":"member","platformId":"friend-id","accountName":"Friend","roles":[{"id":"owner"}]}`+"\n"+
		`{"_type":"message","sender":"self-id","timestamp":1700000000,"type":"text","content":"hello"}`+"\n"+
		`{"_type":"message","sender":"friend-id","timestamp":1700000001,"type":22,"content":"poke"}`+"\n")
	if !supportedChatExport(path) {
		t.Fatal("ChatLab JSONL with a UTF-8 BOM was not recognized")
	}
	rows := readExportRows(t, path)
	if len(rows) != 2 || rows[0].IsSelf == nil || !bool(*rows[0].IsSelf) || rows[1].IsSelf == nil || bool(*rows[1].IsSelf) {
		t.Fatalf("wrong sender directions: %+v", rows)
	}
	if rows[1].Type != "拍一拍" || rows[1].Content != "poke" {
		t.Fatalf("wrong normalized message: %+v", rows[1])
	}
}

func TestMemberRoleDoesNotGuessSelf(t *testing.T) {
	path := writeChatExportFixture(t, "no-owner.jsonl",
		`{"_type":"header","chatlab":{"version":"0.0.2"},"meta":{"name":"Group","type":"group"}}`+"\n"+
			`{"_type":"member","platformId":"group-owner","roles":[{"id":"owner"}]}`+"\n"+
			`{"_type":"message","sender":"group-owner","timestamp":1700000000,"type":"text","content":"hello"}`+"\n")
	rows := readExportRows(t, path)
	if len(rows) != 1 || rows[0].IsSelf != nil {
		t.Fatalf("member role was incorrectly used to infer self: %+v", rows)
	}
}

func TestLegacyJSONLAndInvalidExportDetection(t *testing.T) {
	path := writeChatExportFixture(t, "weflow.jsonl", `{"name":"Friend","user":"friend-id","is_self":false,"ts":1700000000,"type":"text","content":"hello"}`+"\n")
	if !supportedChatExport(path) {
		t.Fatal("supported row-based JSONL was not recognized")
	}
	rows := readExportRows(t, path)
	if len(rows) != 1 || rows[0].IsSelf == nil || bool(*rows[0].IsSelf) || rows[0].User != "friend-id" {
		t.Fatalf("wrong row-based import: %+v", rows)
	}

	legacy := writeChatExportFixture(t, "weflow-export.jsonl", `{"name":"Friend","user":"friend-id","isSend":true,"createTime":1700000000,"type":"text","content":"hello"}`+"\n")
	if !supportedChatExport(legacy) {
		t.Fatal("WeFlow-style createTime JSONL was not recognized")
	}
	legacyRows := readExportRows(t, legacy)
	if len(legacyRows) != 1 || legacyRows[0].IsSelf == nil || !bool(*legacyRows[0].IsSelf) || legacyRows[0].User != "friend-id" {
		t.Fatalf("wrong WeFlow-style normalized row: %+v", legacyRows)
	}

	invalid := writeChatExportFixture(t, "other.json", `{"unrelated":true}`)
	if supportedChatExport(invalid) {
		t.Fatal("unrelated JSON was offered as a chat export")
	}
	if _, err := walkImportRows(invalid, func(JSONLRow, bool) error { return nil }); err == nil {
		t.Fatal("unrelated JSON was imported")
	}
}

func TestUnknownDirectionStaysUnknown(t *testing.T) {
	var message chatExportMessage
	if err := json.Unmarshal([]byte(`{"sender":"someone","timestamp":1700000000,"type":"text","content":"hello"}`), &message); err != nil {
		t.Fatal(err)
	}
	row, valid := normalizeExportMessage(message, chatExportMeta{Name: "Friend", Type: "private"}, "", map[string]bool{
		"self-id": true, "someone": true,
	})
	if !valid || row.IsSelf != nil {
		t.Fatalf("unknown sender direction was guessed: %+v", row)
	}
}
