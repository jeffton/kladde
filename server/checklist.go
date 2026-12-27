package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strings"
)

type checklistRequest struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	Page     int    `json:"page"`
	Position int    `json:"position"`
	Checked  *bool  `json:"checked"`
}

type checklistPage struct {
	Version string            `json:"version,omitempty"`
	Rows    []json.RawMessage `json:"rows"`
	Offset  int               `json:"offset"`
	Count   int               `json:"count"`
	Pages   int               `json:"pages"`
}

func (s *Server) handleChecklist(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireKey(w, r, true)
	if !ok {
		return
	}
	var req checklistRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeError(w, 400, err)
		return
	}

	if req.Page < 0 || (req.Checked == nil && req.Position != 0) ||
		(req.ID == "" && req.Version != "") ||
		(req.Checked != nil && (req.ID == "" || req.Version == "" || req.Position <= 0 || req.Page != 0)) {
		writeError(w, 400, errors.New("invalid checklist request"))
		return
	}

	dir := s.userNotesDir(user.Username)
	if req.ID == "" {
		notes, err := s.listNotes(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			writeError(w, 500, err)
			return
		}
		sort.SliceStable(notes, func(i, j int) bool { return notes[i].Starred && !notes[j].Starred })
		rows := make([][]any, 0, len(notes))
		for _, n := range notes {
			// Connect IQ cannot round-trip non-BMP characters in JSON strings.
			id := base64.RawURLEncoding.EncodeToString([]byte(n.Key))
			rows = append(rows, []any{id, n.Title, n.Collection, n.Starred})
		}
		sendChecklistPage(w, rows, req.Page, "")
		return
	}

	key, decodeErr := base64.RawURLEncoding.DecodeString(req.ID)
	title, collection, err := parseAgentPathValue(string(key), false)
	if decodeErr != nil || err != nil || strings.HasPrefix(title, ".") || strings.HasPrefix(collection, ".") {
		writeError(w, 400, errors.New("invalid id"))
		return
	}
	path, err := s.notePath(dir, title, collection)
	if err != nil {
		writeError(w, 400, err)
		return
	}
	if req.Checked != nil {
		version, err := s.updateCheckbox(path, req)
		switch {
		case errors.Is(err, errChecklistChanged):
			writeError(w, 409, err)
		case errors.Is(err, errNotTask):
			writeError(w, 400, err)
		case err != nil:
			writeNoteLookupError(w, err)
		default:
			writeJSON(w, 200, map[string]string{"version": version})
		}
		return
	}
	if err := rejectSymlink(path); err != nil {
		writeNoteLookupError(w, err)
		return
	}
	source, err := os.ReadFile(path)
	if err != nil {
		writeNoteLookupError(w, err)
		return
	}
	version := checklistVersion(source)
	if req.Version != "" && req.Version != version {
		writeError(w, 409, errChecklistChanged)
		return
	}
	sendChecklistPage(w, checklistRows(source), req.Page, version)
}

func checklistVersion(source []byte) string {
	digest := sha256.Sum256(source)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

var errChecklistChanged = errors.New("note changed")
var errNotTask = errors.New("not a task")

func (s *Server) updateCheckbox(path string, req checklistRequest) (string, error) {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	if err := rejectSymlink(path); err != nil {
		return "", err
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	source, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}
	if req.Version != checklistVersion(source) {
		return "", errChecklistChanged
	}
	for _, row := range checklistRows(source) {
		if row.Position != req.Position || (row.Kind != "todo" && row.Kind != "done") {
			continue
		}
		if *req.Checked == (row.Kind == "done") {
			return req.Version, nil
		}
		source[row.Position] = ' '
		if *req.Checked {
			source[row.Position] = 'x'
		}
		current, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if !os.SameFile(info, current) || !current.ModTime().Equal(info.ModTime()) {
			return "", errChecklistChanged
		}
		if _, err := file.WriteAt(source[row.Position:row.Position+1], int64(row.Position)); err != nil {
			return "", err
		}
		if err := file.Sync(); err != nil {
			return "", err
		}
		return checklistVersion(source), nil
	}
	return "", errNotTask
}

func sendChecklistPage[T any](w http.ResponseWriter, rows []T, page int, version string) {
	// Limit a single BLE transfer, not the size of the note.
	const pageBytes = 12 * 1024
	result := checklistPage{Version: version, Count: len(rows), Rows: []json.RawMessage{}, Pages: 1}
	size := 0
	for i, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			writeError(w, 500, err)
			return
		}
		if size > 0 && size+len(encoded)+1 > pageBytes {
			size = 0
			result.Pages++
			if page == result.Pages-1 {
				result.Offset = i
			}
		}
		size += len(encoded) + 1
		if page == result.Pages-1 {
			result.Rows = append(result.Rows, encoded)
		}
	}
	if page >= result.Pages {
		writeError(w, 409, errors.New("page no longer exists"))
		return
	}
	writeJSON(w, 200, result)
}
