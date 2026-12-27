package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func checklistTest(t *testing.T) (*Server, string, string) {
	t.Helper()
	s, token, user := makeAgentTestServer(t, true)
	keys, err := loadAPIKeys(s.apiKeysFile)
	if err != nil {
		t.Fatal(err)
	}
	keys[0].Checklist = true
	if err := saveAPIKeys(s.apiKeysFile, keys); err != nil {
		t.Fatal(err)
	}
	return s, token, s.userNotesDir(user)
}

func checklistCall(s *Server, token string, req checklistRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	s.handleChecklist(w, authRequest("POST", "/api/checklist", token, string(body)))
	return w
}

func TestChecklistScopeAndOrder(t *testing.T) {
	s, token, dir := checklistTest(t)
	for _, test := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"PUT", "/api/notes/A", s.handleAgentNoteByPath},
		{"PATCH", "/api/notes/A", s.handleAgentNoteByPath},
		{"DELETE", "/api/notes/A", s.handleAgentNoteByPath},
		{"PUT", "/api/move", s.handleAgentMove},
		{"GET", "/api/notes", s.handleAgentNotes},
	} {
		w := httptest.NewRecorder()
		test.handler(w, authRequest(test.method, test.path, token, ""))
		if w.Code != 403 {
			t.Errorf("%s %s: %d", test.method, test.path, w.Code)
		}
	}
	if w := checklistCall(s, "", checklistRequest{}); w.Code != 401 {
		t.Fatalf("missing key: %d", w.Code)
	}
	for i, title := range []string{"🥕 Indkøb", "Gamle", "I dag", "Nye"} {
		if _, _, err := s.saveNote(dir, title, "plan", "tekst"); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(int64(i+1), 0)
		if err := os.Chtimes(filepath.Join(dir, "plan", title+".md"), stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if err := s.setNoteStarred(dir, "plan/"+title, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	w := checklistCall(s, token, checklistRequest{})
	var page checklistPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Rows) != 4 {
		t.Fatal(w.Body.String())
	}
	for i, title := range []string{"I dag", "🥕 Indkøb", "Nye", "Gamle"} {
		var row []any
		if err := json.Unmarshal(page.Rows[i], &row); err != nil {
			t.Fatal(err)
		}
		if row[1] != title || row[2] != "plan" || row[3] != (i < 2) {
			t.Fatalf("order: %s", w.Body)
		}
		if response := checklistCall(s, token, checklistRequest{ID: row[0].(string)}); response.Code != 200 {
			t.Fatal(response.Body.String())
		}
	}
	other, readOnly, _ := makeAgentTestServer(t, true)
	if res := checklistCall(other, readOnly, checklistRequest{}); res.Code != 403 {
		t.Fatal("read-only key accepted")
	}
}

func TestChecklistMarkerIsTheOnlyChange(t *testing.T) {
	s, token, dir := checklistTest(t)
	content := "# På tur\r\n\r\n- [ ] **Æbler** og [te](https://example.com)\r\n  + [X] Mælk\r\n* [ ] Mælk\r\n* [ ] Mælk\r\n\r\n```md\r\n- [ ] Kode\r\n```\r\n\r\n1. [ ] Tal\r\n\r\n- [x]ikke en boks\r\n\r\n\\- [ ] Eksempel\r\n"
	if _, _, err := s.saveNote(dir, "Tur", "plan", content); err != nil {
		t.Fatal(err)
	}
	id := base64.RawURLEncoding.EncodeToString([]byte("plan/Tur"))
	w := checklistCall(s, token, checklistRequest{ID: id})
	var page checklistPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.Body.String(), "Æbler og te") || strings.Contains(w.Body.String(), "https://") || strings.Count(w.Body.String(), `"todo"`) != 3 || strings.Count(w.Body.String(), `"done"`) != 1 {
		t.Fatal(w.Body.String())
	}
	req := checklistRequest{ID: id, Version: page.Version, Checked: new(true)}
	for _, excerpt := range []string{"[ ] Kode", "[ ] Tal", "[x]ikke", "[ ] Eksempel", "**Æbler"} {
		req.Position = strings.Index(content, excerpt) + 1
		if res := checklistCall(s, token, req); res.Code != 400 {
			t.Fatalf("accepted non-task %q: %d", excerpt, res.Code)
		}
	}
	req.Position = strings.LastIndex(content, "[ ] Mælk") + 1
	updated := checklistCall(s, token, req)
	if updated.Code != 200 {
		t.Fatal(updated.Body.String())
	}
	want := content[:req.Position] + "x" + content[req.Position+1:]
	if note, err := s.getNote(dir, "Tur", "plan"); err != nil || note.Content != want {
		t.Fatalf("bad edit %v: %v", note, err)
	}
	if replay := checklistCall(s, token, req); replay.Code != 409 {
		t.Fatalf("accepted stale write: %d", replay.Code)
	}
	if err := json.Unmarshal(updated.Body.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	req.Checked = new(false)
	if res := checklistCall(s, token, req); res.Code != 200 {
		t.Fatal(res.Body.String())
	}
	if note, err := s.getNote(dir, "Tur", "plan"); err != nil || note.Content != content {
		t.Fatalf("bad undo: %v", err)
	}
}

func TestChecklistConcurrentChanges(t *testing.T) {
	s, token, dir := checklistTest(t)
	original := "- [ ] One\n- [ ] Two"
	if _, _, err := s.saveNote(dir, "Test", "", original); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "Test.md")
	req := checklistRequest{ID: base64.RawURLEncoding.EncodeToString([]byte("Test")), Version: checklistVersion([]byte(original)), Checked: new(true)}
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, pos := range []int{3, 13} {
		wg.Go(func() {
			edit := req
			edit.Position = pos
			codes <- checklistCall(s, token, edit).Code
		})
	}
	wg.Wait()
	a, b := <-codes, <-codes
	if !((a == 200 && b == 409) || (b == 200 && a == 409)) {
		t.Fatalf("statuses: %d %d", a, b)
	}
	updated := "- [ ] New\n" + original
	if _, _, err := s.saveNote(dir, "Test", "", updated); err != nil {
		t.Fatal(err)
	}
	req.Position = 3
	if got := checklistCall(s, token, req); got.Code != 409 {
		t.Fatal(got.Code)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != updated {
		t.Fatalf("overwrote user changes: %s %v", got, err)
	}
	if err := s.deleteNote(dir, "Test", ""); err != nil {
		t.Fatal(err)
	}
	if got := checklistCall(s, token, req); got.Code != 404 {
		t.Fatal(got.Code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("deleted note resurrected")
	}
}

func TestChecklistEmptyItemsAndReference(t *testing.T) {
	rows := checklistRows([]byte("- [ ] \n- [x] \n- [x] Mel\n\n[x]: https://example.org\n"))
	if len(rows) != 3 || rows[0].Kind != "todo" || rows[1].Kind != "done" || rows[2].Text != "Mel" {
		t.Fatal(rows)
	}
}

func TestChecklistRequestModes(t *testing.T) {
	s, token, dir := checklistTest(t)
	if w := checklistCall(s, token, checklistRequest{}); w.Code != 200 || !strings.Contains(w.Body.String(), `"rows":[]`) {
		t.Fatal(w.Code, w.Body)
	}
	if _, _, err := s.saveNote(dir, "A", "", "text"); err != nil {
		t.Fatal(err)
	}
	for _, req := range []checklistRequest{{Page: -1}, {Version: "abc"}, {ID: "A", Position: 5}, {Checked: new(true)}} {
		if res := checklistCall(s, token, req); res.Code != 400 {
			t.Fatal(res.Code, req)
		}
	}
	if res := checklistCall(s, token, checklistRequest{ID: base64.RawURLEncoding.EncodeToString([]byte("A")), Version: "old"}); res.Code != 409 {
		t.Fatal(res.Code)
	}
	args := []string{"--username", "sample", "--name", "test", "--checklist", "--keys", s.apiKeysFile}
	if err := runAddAPIKey(append(args, "--readonly")); err == nil {
		t.Fatal("conflicting scopes accepted")
	}
}

func TestChecklistLongNote(t *testing.T) {
	raw := strings.Repeat("ø", 17000) + "\n\n" + strings.Repeat("- [ ] **Brød**\n", 510)
	rows := checklistRows([]byte(raw))
	var joined bytes.Buffer
	seen := 0
	for i := 0; ; i++ {
		w := httptest.NewRecorder()
		sendChecklistPage(w, rows, i, "demo")
		var page checklistPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Offset != seen || page.Pages < 3 || w.Body.Len() > 13*1024 || len(page.Rows) == 0 {
			t.Fatal("page bounds", i, page.Offset, seen, w.Body.Len())
		}
		for _, raw := range page.Rows {
			var row []any
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			fmt.Fprint(&joined, row[1])
			seen++
		}
		if i+1 == page.Pages {
			break
		}
	}
	if joined.String() != strings.Repeat("ø", 17000)+strings.Repeat("Brød", 510) {
		t.Fatal("text lost at page boundary")
	}
}
