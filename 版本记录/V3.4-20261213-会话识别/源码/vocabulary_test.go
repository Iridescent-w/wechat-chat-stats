package main

import (
	"strings"
	"testing"
)

func TestVocabularyBoundariesCountsAndSegmentation(t *testing.T) {
	l := newLexicon()
	l.add("今天很开心，开心！[微笑] https://example.com/秘密")
	l.add("开心")
	if l.words["开心"] == nil || l.words["开心"].Count != 3 || l.words["开心"].Messages != 2 {
		t.Fatalf("wrong word counts: %+v", l.words["开心"])
	}
	if l.words["天很"] != nil || l.characters["秘"] != nil || l.characters["微"] != nil {
		t.Fatal("substring or removed noise leaked into vocabulary")
	}
	l.add("嗯！")
	l.add("我喜欢嗯")
	if l.replies["嗯"].Count != 1 || l.characters["嗯"].Count != 2 {
		t.Fatal("standalone replies must differ from full-text characters")
	}
	l.add("我不知道，我不知道")
	if p := l.phrases["我不知道"]; p == nil || p.Count != 2 || p.Messages != 1 {
		t.Fatal("phrase counts must preserve complete clauses and message counts")
	}
	l.add(strings.Repeat("的", 100) + "银河")
	if l.characters["的"].Count != 100 || l.characters["河"] == nil {
		t.Fatal("common characters or long-message tail was dropped")
	}
}

func TestVocabularyAllMessagesAndGlobalScope(t *testing.T) {
	d := testDB(t)
	tx, err := d.conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare("INSERT INTO msgs (name,is_self,ts,type,content,sig) VALUES (?,?,?,?,?,?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30002; i++ {
		content := "[微笑]"
		if i == 30001 {
			content = "尾巴银河"
		}
		if _, err = stmt.Exec("one", 1, i+1700000000, "文本", content, i); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = d.conn.Exec("INSERT INTO msgs (name,is_self,ts,type,content,sig) VALUES ('two',0,1700000001,'文本','嗯嗯','other')"); err != nil {
		t.Fatal(err)
	}
	st := d.Stats("one")
	if st["error"] != nil {
		t.Fatal(st["error"])
	}
	v := st["vocabulary"].(map[string]interface{})
	if v["texts"] != int64(30002) {
		t.Fatal("text messages were sampled")
	}
	characters := v["characters"].(map[string]interface{})["self"].([]termCount)
	found := false
	for _, c := range characters {
		if c.Term == "河" {
			found = true
		}
	}
	if !found {
		t.Fatal("message after old 30000 limit was excluded")
	}
	g := d.GlobalCharacters()
	if g["texts"] != int64(30003) {
		t.Fatal("global scope excluded another conversation")
	}
	others := g["characters"].(map[string]interface{})["other"].([]termCount)
	if len(others) != 1 || others[0].Term != "嗯" || others[0].Count != 2 || others[0].Messages != 1 {
		t.Fatalf("wrong global other attribution: %+v", others)
	}
}

func TestMergedTermsAndStableTies(t *testing.T) {
	a, b := newLexicon(), newLexicon()
	a.add("好")
	b.add("好")
	report := lexiconReport(a, b)
	replies := report["replies"].(map[string]interface{})["all"].([]termCount)
	if len(replies) != 1 || replies[0].Count != 2 || replies[0].Messages != 2 {
		t.Fatal("combined counts must merge before truncation")
	}
	if a.replies["好"].Count != 1 {
		t.Fatal("merge mutated individual results")
	}
	counts := termCounts{}
	counts.add("乙", map[string]bool{})
	counts.add("甲", map[string]bool{})
	first, second := counts.top(2, 1), counts.top(2, 1)
	if first[0].Term != second[0].Term || first[0].Term > first[1].Term {
		t.Fatal("equal counts must sort consistently by term")
	}
}
