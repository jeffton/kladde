package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxMarkdownBodySize = 8 << 20 // 8MB

type AgentNoteMeta struct {
	Path       string `json:"path"`
	Title      string `json:"title"`
	Collection string `json:"collection,omitempty"`
	UpdatedAt  string `json:"updatedAt"`
}

type AgentSearchMatch struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type AgentSearchResult struct {
	Path       string             `json:"path"`
	Title      string             `json:"title"`
	Collection string             `json:"collection,omitempty"`
	Matches    []AgentSearchMatch `json:"matches"`
}

func agentNotePath(title, collection string) string {
	if collection == "" {
		return title
	}
	return collection + "/" + title
}

func parseAgentPathValue(raw string, unescape bool) (string, string, error) {
	raw = strings.TrimSpace(strings.Trim(raw, "/"))
	if raw == "" {
		return "", "", errors.New("invalid note path")
	}

	parts := strings.Split(raw, "/")
	if len(parts) > 2 {
		return "", "", errors.New("invalid note path")
	}

	values := make([]string, 0, len(parts))
	for _, part := range parts {
		value := part
		if unescape {
			decoded, err := url.PathUnescape(part)
			if err != nil {
				return "", "", errors.New("invalid note path encoding")
			}
			value = decoded
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return "", "", errors.New("invalid note path")
		}
		values = append(values, value)
	}

	title := values[len(values)-1]
	collection := ""
	if len(values) == 2 {
		collection = values[0]
	}

	if err := validateTitle(title); err != nil {
		return "", "", err
	}
	if err := validateCollection(collection); err != nil {
		return "", "", err
	}

	return title, collection, nil
}

func parseAgentNotePath(r *http.Request) (string, string, error) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/notes/")
	return parseAgentPathValue(rest, true)
}

func writeMarkdown(w http.ResponseWriter, status int, content string) {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(content))
}

func (s *Server) handleAgentAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/api" {
		s.handleAPINotFound(w, r)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"kladde": "0.1.0",
		"endpoints": map[string]string{
			"GET /api":                  "Self-documenting API info",
			"GET /api/notes":            "List all notes (JSON)",
			"GET /api/notes/{path}":     "Read note (markdown)",
			"PUT /api/notes/{path}":     "Write a whole note (markdown body or JSON: {content})",
			"PATCH /api/notes/{path}":   "Find-and-replace (JSON: {find, replace})",
			"DELETE /api/notes/{path}":  "Delete note",
			"PUT /api/move":             "Move/rename note (JSON: {from, to})",
			"GET /api/search?q={query}": "Full-text search across notes (JSON)",
		},
		"auth":      "Bearer token in Authorization header",
		"edit-time": "Capture X-Kladde-Edited-At (UTC RFC3339) at edit time and reuse it for retries. Newest edit wins per note. Synchronous requests without it use server time.",
		"content-type": map[string]string{
			"GET /api/notes/{path}":   "text/markdown",
			"PUT /api/notes/{path}":   "text/markdown or application/json",
			"PATCH /api/notes/{path}": "application/json request, text/markdown response",
			"PUT /api/move":           "application/json",
			"GET /api/notes":          "application/json",
			"GET /api/search":         "application/json",
			"errors":                  "application/json",
		},
		"token-format": "kld_<id>.<secret>",
	})
}

func (s *Server) handleAgentNotes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	principal, ok := s.requireAPIKey(w, r)
	if !ok {
		return
	}

	userDir := s.userNotesDir(principal.Username)
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	notes, err := s.listNotes(userDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	if r.URL.Query().Has("page") {
		sort.SliceStable(notes, func(i, j int) bool { return notes[i].Starred && !notes[j].Starred })
		rows := make([][]any, 0, len(notes))
		digest := sha256.New()
		for _, n := range notes {
			href := (&url.URL{Path: "/api/notes/" + n.Key}).EscapedPath()
			updated := n.UpdatedAt.UTC().Format(time.RFC3339Nano)
			rows = append(rows, []any{href, n.Title, n.Collection, n.Starred, updated})
			fmt.Fprintf(digest, "%s\t%t\t%s\n", href, n.Starred, updated)
		}
		writePage(w, r, rows, fmt.Sprintf("%x", digest.Sum(nil)))
		return
	}

	result := make([]AgentNoteMeta, 0, len(notes))
	for _, note := range notes {
		result = append(result, AgentNoteMeta{
			Path:       agentNotePath(note.Title, note.Collection),
			Title:      note.Title,
			Collection: note.Collection,
			UpdatedAt:  note.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}

	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleAgentNoteByPath(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireAPIKey(w, r)
	if !ok {
		return
	}

	userDir := s.userNotesDir(principal.Username)
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	title, collection, err := parseAgentNotePath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	switch r.Method {
	case http.MethodGet:
		note, err := s.getNote(userDir, title, collection)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				writeError(w, http.StatusNotFound, errors.New("note not found"))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeAgentNote(w, r, note)
	case http.MethodPut:
		if principal.ReadOnly {
			writeError(w, http.StatusForbidden, errors.New("api key is read-only"))
			return
		}

		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType == "application/json" {
			s.saveNoteResponse(w, r, noteRoute{
				username: principal.Username, dir: userDir, title: title, collection: collection,
			})
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMarkdownBodySize))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				writeError(w, http.StatusRequestEntityTooLarge, bodyLimitError(limit))
				return
			}
			writeError(w, http.StatusBadRequest, err)
			return
		}

		at, ok := editTime(w, r)
		if !ok {
			return
		}
		note, action, err := s.saveNoteAt(userDir, title, collection, string(body), at)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		if note == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status := http.StatusOK
		if action == "created" {
			status = http.StatusCreated
		}
		writeMarkdown(w, status, note.Content)
	case http.MethodPatch:
		if principal.ReadOnly {
			writeError(w, http.StatusForbidden, errors.New("api key is read-only"))
			return
		}

		var payload agentPatch
		if err := decodeJSONBody(w, r, &payload); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if payload.Find == "" {
			writeError(w, http.StatusBadRequest, errors.New("find must not be empty"))
			return
		}

		at, ok := editTime(w, r)
		if !ok {
			return
		}
		updated, status, err := s.patchNote(userDir, title, collection, payload, at)
		if err != nil {
			writeError(w, status, err)
			return
		}
		writeMarkdown(w, http.StatusOK, updated.Content)
	case http.MethodDelete:
		if principal.ReadOnly {
			writeError(w, http.StatusForbidden, errors.New("api key is read-only"))
			return
		}

		s.deleteNoteResponse(w, r, noteRoute{username: principal.Username, dir: userDir, title: title, collection: collection})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func noteRevision(note *Note) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(note.Content)))
}

func writeAgentNote(w http.ResponseWriter, r *http.Request, note *Note) {
	if r.URL.Query().Has("page") {
		rows := strings.Split(note.Content, "\n")
		if r.URL.Query().Get("encoding") == "base64" {
			for i, line := range rows {
				rows[i] = base64.StdEncoding.EncodeToString([]byte(line))
			}
		}
		writePage(w, r, rows, noteRevision(note))
		return
	}
	writeMarkdown(w, http.StatusOK, note.Content)
}

func writePage[T any](w http.ResponseWriter, r *http.Request, rows []T, revision string) {
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 0 {
		writeError(w, http.StatusBadRequest, errors.New("invalid page"))
		return
	}
	// Leave room for the serialized JSON in a Connect IQ response.
	const size = 8 * 1024
	starts := []int{0}
	used := 0
	for i, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if used > 0 && used+len(encoded)+1 > size {
			starts = append(starts, i)
			used = 0
		}
		used += len(encoded) + 1
	}
	if page >= len(starts) {
		writeError(w, http.StatusConflict, errors.New("page no longer exists"))
		return
	}
	starts = append(starts, len(rows))
	writeJSON(w, http.StatusOK, map[string]any{
		"rows": rows[starts[page]:starts[page+1]], "offset": starts[page],
		"pages": len(starts) - 1, "count": len(rows), "revision": revision,
	})
}

type agentPatch struct {
	Find    string `json:"find"`
	Replace string `json:"replace"`
}

func (patch agentPatch) apply(text string) (string, error) {
	count := strings.Count(text, patch.Find)
	if count == 0 {
		return "", errors.New("find string not found")
	}
	if count > 1 {
		return "", fmt.Errorf("find string matched %d locations; expected exactly 1", count)
	}
	return strings.Replace(text, patch.Find, patch.Replace, 1), nil
}

func (s *Server) patchNote(dir, title, collection string, patch agentPatch, at time.Time) (*Note, int, error) {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	note, err := s.getNote(dir, title, collection)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, http.StatusNotFound, errors.New("note not found")
	}
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if !at.After(note.UpdatedAt) {
		return note, http.StatusOK, nil
	}
	updated, err := patch.apply(note.Content)
	if err != nil {
		return nil, http.StatusConflict, err
	}
	if updated == note.Content {
		return note, http.StatusOK, nil
	}
	saved, _, err := s.saveNoteLocked(dir, title, collection, updated, at)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return saved, http.StatusOK, nil
}

func (s *Server) handleAgentMove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	principal, ok := s.requireAPIKey(w, r)
	if !ok {
		return
	}
	if principal.ReadOnly {
		writeError(w, http.StatusForbidden, errors.New("api key is read-only"))
		return
	}

	var payload struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decodeJSONBody(w, r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	oldTitle, oldCollection, err := parseAgentPathValue(payload.From, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid from path: %w", err))
		return
	}
	newTitle, newCollection, err := parseAgentPathValue(payload.To, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid to path: %w", err))
		return
	}

	userDir := s.userNotesDir(principal.Username)
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	at, ok := editTime(w, r)
	if !ok {
		return
	}
	note, err := s.renameNoteAt(userDir, oldTitle, oldCollection, newTitle, newCollection, nil, at)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeError(w, http.StatusNotFound, errors.New("note not found"))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	if note == nil || note.Key == noteStorageKey(oldTitle, oldCollection) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	oldFile := shareFileRef(principal.Username, oldTitle, oldCollection)
	newFile := shareFileRef(principal.Username, note.Title, note.Collection)
	if err := s.retargetSharesForFile(oldFile, newFile); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"from": payload.From,
		"to":   agentNotePath(note.Title, note.Collection),
	})
}

func (s *Server) handleAgentSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	principal, ok := s.requireAPIKey(w, r)
	if !ok {
		return
	}

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeError(w, http.StatusBadRequest, errors.New("q is required"))
		return
	}
	needle := strings.ToLower(query)

	userDir := s.userNotesDir(principal.Username)
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	notes, err := s.listNotes(userDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	results := make([]AgentSearchResult, 0)
	for _, meta := range notes {
		note, err := s.getNote(userDir, meta.Title, meta.Collection)
		if err != nil {
			continue
		}

		matches := make([]AgentSearchMatch, 0)
		scanner := bufio.NewScanner(strings.NewReader(note.Content))
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if strings.Contains(strings.ToLower(line), needle) {
				matches = append(matches, AgentSearchMatch{Line: lineNo, Text: line})
			}
		}
		if len(matches) == 0 {
			continue
		}

		results = append(results, AgentSearchResult{
			Path:       agentNotePath(meta.Title, meta.Collection),
			Title:      meta.Title,
			Collection: meta.Collection,
			Matches:    matches,
		})
	}

	writeJSON(w, http.StatusOK, results)
}
