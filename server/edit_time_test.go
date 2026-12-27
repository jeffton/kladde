package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type editFixture struct {
	t           *testing.T
	server      *Server
	token, user string
	mux         *http.ServeMux
}

func editStamp(ms int) time.Time {
	return time.Date(2026, 1, 1, 12, 0, 0, ms*int(time.Millisecond), time.UTC)
}

func newEditFixture(t *testing.T) *editFixture {
	s, token, user := makeAgentTestServer(t, false)
	f := &editFixture{t: t, server: s, token: token, user: user}
	f.bind()
	return f
}

func (f *editFixture) bind() {
	s := f.server
	s.sessions = map[string]Session{"sid": {User: SessionUser{Username: f.user}, ExpiresAt: time.Now().Add(time.Hour)}}
	f.mux = http.NewServeMux()
	f.mux.HandleFunc("/client-api/notes", s.handleNotes)
	f.mux.HandleFunc("/client-api/notes/", s.handleNoteByTitle)
	f.mux.HandleFunc("/client-api/share/", s.handleSharedNoteAPI)
	f.mux.HandleFunc("/api/notes/", s.handleAgentNoteByPath)
	f.mux.HandleFunc("/api/move", s.handleAgentMove)
}

func (f *editFixture) send(method, path, body string, ms, want int) string {
	f.t.Helper()
	req := authRequest(method, path, f.token, body)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	req.Header.Set("X-Kladde-Edited-At", editStamp(ms).Format(time.RFC3339Nano))
	if strings.HasPrefix(body, "{") {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if rec.Code != want {
		f.t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
	}
	return strings.TrimSpace(rec.Body.String())
}

func (f *editFixture) expect(key, content string, ms int) {
	f.t.Helper()
	note, err := f.server.getNote(f.server.userNotesDir(f.user), key, "")
	if err != nil || note.Content != content || !note.UpdatedAt.Equal(editStamp(ms)) {
		f.t.Fatalf("%s: expected %q at %d, got %+v: %v", key, content, ms, note, err)
	}
}

func (f *editFixture) watch(content string, ms int, saved bool) {
	f.t.Helper()
	payload := fmt.Sprintf(`{"contentBase64":"%s"}`, base64.StdEncoding.EncodeToString([]byte(content)))
	result := f.send("PUT", "/api/notes/Plan?return=minimal", payload, ms, 200)
	if result != fmt.Sprintf(`{"saved":%t}`, saved) {
		f.t.Fatalf("unexpected watch response %s", result)
	}
}

func TestLatestEditWinsAcrossClients(t *testing.T) {
	f := newEditFixture(t)
	f.send("PUT", "/api/notes/Plan", "API", 1, 201)
	token, err := f.server.createShare(shareFileRef(f.user, "Plan", ""), shareModeEdit)
	if err != nil {
		t.Fatal(err)
	}
	shared := "/client-api/share/" + token + "/note"
	const web = "/client-api/notes/Plan"
	f.send("PUT", web, `{"content":"- [ ] Web"}`, 3, 200)
	f.watch("- [x] Offline", 2, false)
	f.expect("Plan", "- [ ] Web", 3)
	const snapshot = "- [x] 🛒 æøå\r\n"
	f.watch(snapshot, 6, true)
	f.watch(snapshot, 6, false)
	for _, path := range []string{shared, web} {
		var current Note
		response := f.send("PUT", path, `{"content":"stale"}`, 5, 200)
		if json.Unmarshal([]byte(response), &current) != nil || current.Content != snapshot {
			t.Fatalf("did not return winner: %s", response)
		}
	}
	f.send("PUT", shared, `{"content":"shared"}`, 7, 200)
	f.send("PUT", "/api/notes/Plan", "equal", 7, 200)
	f.send("PATCH", "/api/notes/Plan", `{"find":"shared","replace":"stale"}`, 6, 200)
	f.expect("Plan", "shared", 7)
	f.send("PATCH", "/api/notes/Plan", `{"find":"shared","replace":"new"}`, 8, 200)
	f.expect("Plan", "new", 8)
	f.send("PUT", web, `{"content":"web again"}`, 10, 200)
	f.watch("- [x] Offline", 9, false)
	f.expect("Plan", "web again", 10)
}

func TestDeleteAndMoveClocksSurviveRestart(t *testing.T) {
	f := newEditFixture(t)
	const web = "/client-api/notes/Plan"
	f.send("POST", "/client-api/notes", `{"title":"Plan","content":"original"}`, 4, 201)
	f.send("DELETE", web, "", 1, 204)
	f.send("PUT", web+"/rename", `{"newTitle":"Stale"}`, 3, 200)
	f.expect("Plan", "original", 4)
	f.send("PUT", web+"/rename", `{"newTitle":"Moved","content":"offline"}`, 6, 200)
	f.expect("Moved", "offline", 6)
	f.send("PUT", "/api/notes/Moved", "stale", 5, 200)
	f.send("DELETE", "/api/notes/Moved", "", 5, 204)
	f.expect("Moved", "offline", 6)
	f.send("PUT", "/api/move", `{"from":"Moved","to":"Plan"}`, 8, 200)
	f.expect("Plan", "offline", 8)
	f.send("DELETE", "/api/notes/Plan", "", 10, 200)

	s := f.server
	f.server = &Server{notesBaseDir: s.notesBaseDir, apiKeysFile: s.apiKeysFile, sharesFile: s.sharesFile, hub: NewHub()}
	f.bind()
	f.watch("late", 9, false)
	f.send("PUT", web, `{"content":"tie"}`, 10, 204)
	f.send("PUT", "/api/notes/Moved", "stale", 7, 204)
	for _, name := range []string{"Moved", "Plan"} {
		if _, err := os.Stat(filepath.Join(s.userNotesDir(f.user), name+".md")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s restored: %v", name, err)
		}
	}
	f.watch("recreated", 11, true)
	f.expect("Plan", "recreated", 11)
}

func TestUntimedDeletesAndFutureClocks(t *testing.T) {
	f := newEditFixture(t)
	dir := f.server.userNotesDir(f.user)
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, authRequest("DELETE", "/api/notes/Missing", f.token, ""))
	if rec.Code != 404 {
		t.Fatalf("unknown note: %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, ".deleted.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("spurious tombstone: %v", err)
	}

	req := authRequest("PUT", "/api/notes/Plan", f.token, "incorrect clock")
	req.Header.Set("X-Kladde-Edited-At", time.Now().Add(time.Hour).Format(time.RFC3339))
	rec = httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("seed note: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	f.mux.ServeHTTP(rec, authRequest("PUT", "/api/notes/Plan", f.token, "fresh"))
	if rec.Code != 200 || rec.Body.String() != "fresh" {
		t.Fatalf("clock locked: %d %q", rec.Code, rec.Body.String())
	}
	req = authRequest("PUT", "/client-api/notes/Plan", f.token, `{"content":"old PWA"}`)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	req.Header.Set(changeOriginHeader, "old-browser")
	rec = httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("unstamped offline client: %d", rec.Code)
	}
}

func TestDirtyRenameWithNewerDeletionAtDestination(t *testing.T) {
	f := newEditFixture(t)
	f.send("PUT", "/api/notes/Plan", "original", 1, 201)
	f.send("PUT", "/api/notes/Archive", "old", 2, 201)
	f.send("DELETE", "/api/notes/Archive", "", 6, 200)
	f.send("PUT", "/client-api/notes/Plan/rename", `{"newTitle":"Archive","content":"new"}`, 5, 200)
	f.expect("Plan", "new", 5)
	f.send("GET", "/api/notes/Archive", "", 7, 404)
}

func TestExistingAndExternalFileClocks(t *testing.T) {
	f := newEditFixture(t)
	s := f.server
	dir := s.userNotesDir(f.user)
	path := filepath.Join(dir, "Plan.md")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, editStamp(5), editStamp(5)); err != nil {
		t.Fatal(err)
	}
	f.watch("older", 3, false)
	f.expect("Plan", "existing", 5)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := s.observePath(path, "Plan", dir, editStamp(10)); err != nil {
		t.Fatal(err)
	}
	f.watch("older", 9, false)
	if err := os.WriteFile(path, []byte("recreated"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := s.observePath(path, "Plan", dir, editStamp(12)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := s.observePath(path, "Plan", dir, editStamp(14)); err != nil {
		t.Fatal(err)
	}
	f.watch("older again", 13, false)
	f.watch("new", 15, true)
	f.expect("Plan", "new", 15)
}
