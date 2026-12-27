package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func editTime(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	stamp := r.Header.Get("X-Kladde-Edited-At")
	now := time.Now().UTC()
	if stamp == "" && readChangeOrigin(r) == "" {
		return now, true
	}
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		writeError(w, http.StatusBadRequest, errors.New("invalid X-Kladde-Edited-At"))
		return time.Time{}, false
	}
	if t.After(now) {
		return now, true
	}
	return t.UTC(), true
}

type deletions map[string]time.Time

func loadDeletions(dir string) (deletions, error) {
	data, err := os.ReadFile(filepath.Join(dir, ".deleted.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return deletions{}, nil
	}
	if err != nil {
		return nil, err
	}
	entries := deletions{}
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func (entries deletions) save(dir string) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, ".deleted.json"), append(data, '\n'), 0o664)
}

func (s *Server) observePath(path, key, dir string, at time.Time) error {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	_, statErr := os.Lstat(path)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	entries, err := loadDeletions(dir)
	if err != nil {
		return err
	}
	_, deleted := entries[key]
	if deleted == (statErr != nil) {
		return nil
	}
	if statErr == nil {
		delete(entries, key)
	} else {
		entries[key] = at
	}
	return entries.save(dir)
}
