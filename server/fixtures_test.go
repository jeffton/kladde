package main

import "time"

func (s *Server) createNote(dir, title, collection, content string) (*Note, error) {
	return s.createNoteAt(dir, title, collection, content, time.Now().UTC())
}
func (s *Server) saveNote(dir, title, collection, content string) (*Note, string, error) {
	return s.saveNoteAt(dir, title, collection, content, time.Now().UTC())
}
